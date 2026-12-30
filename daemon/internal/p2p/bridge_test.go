package p2p

import (
	"bytes"
	"context"
	"crypto/rand"
	"errors"
	"net/http/httptest"
	"path/filepath"
	"testing"
	"time"

	"github.com/pion/webrtc/v4"
	"pane/daemon/internal/crypto"
	"pane/daemon/internal/scheduler"
	"pane/daemon/internal/signaling"
	"pane/daemon/internal/signalrelay"
	"pane/daemon/internal/store"
)

func check(t *testing.T, err error) {
	t.Helper()
	if err != nil {
		t.Fatal(err)
	}
}

func TestNoTURN(t *testing.T) {
	if servers, err := iceServers(nil); err != nil || len(servers) != 0 {
		t.Fatal("host-only gathering has an ICE server", servers, err)
	}
	servers := []string{"example.org:3478", "stun:one.example.org:3478", "stun:[2001:db8::2]:3478", "stun:192.0.2.1:3478"}
	if got, err := iceServers(servers); err != nil || len(got) != 4 {
		t.Fatal(got, err)
	}
	if _, err := iceServers(append(servers, "stun:five.example.org:3478")); !errors.Is(err, signaling.ErrCandidate) {
		t.Fatal("accepted too many ICE servers", err)
	}
	for _, bad := range []string{"turn:example.org:443", "turns:example.org:443", "TURN:host:1", "stun:turn:123", "stuns:host:1", "stun:example.org:3478?transport=tcp"} {
		if _, err := iceServers([]string{bad}); err == nil {
			t.Fatal(bad)
		}
	}
	if got, err := iceServers([]string{"stun:example.org:3478", "[::1]:123"}); err != nil || len(got) != 2 || got[1].URLs[0] != "stun:[::1]:123" {
		t.Fatal(got, err)
	}
	for _, remote := range []bool{false, true} {
		p := &webrtc.ICECandidatePair{Local: &webrtc.ICECandidate{Typ: webrtc.ICECandidateTypeHost, Address: "127.0.0.1", Port: 1}, Remote: &webrtc.ICECandidate{Typ: webrtc.ICECandidateTypeHost, Address: "127.0.0.1", Port: 2}}
		if remote {
			p.Remote.Typ = webrtc.ICECandidateTypeRelay
		} else {
			p.Local.Typ = webrtc.ICECandidateTypeRelay
		}
		if _, err := selected(p); !errors.Is(err, signaling.ErrCandidate) {
			t.Fatal("relay accepted", err)
		}
	}
}

func loopbackBridges(t *testing.T, dial func(context.Context, Config) (*Bridge, error)) (*Bridge, *Bridge) {
	t.Helper()
	ctx, cancel := context.WithTimeout(t.Context(), 12*time.Second)
	t.Cleanup(cancel)
	srv := httptest.NewServer(signalrelay.New(signalrelay.Config{}))
	t.Cleanup(srv.Close)
	open := func(id string) *store.Store {
		db, err := store.Open(filepath.Join(t.TempDir(), "pair.db"), id)
		check(t, err)
		t.Cleanup(func() { db.Close() })
		return db
	}
	host, phone := open("host"), open("phone")
	key := make([]byte, 32)
	rand.Read(key)
	check(t, host.Pair("phone", phone.Identity().SPKI(), key, time.Now()))
	check(t, phone.Pair("host", host.Identity().SPKI(), key, time.Now()))
	now := time.Now()
	config := func(local, peer *store.Store) Config {
		m, err := signaling.NewMailbox(local, peer.LocalID(), srv.URL)
		check(t, err)
		t.Cleanup(m.Close)
		channel, err := m.Channel("host", now)
		check(t, err)
		return Config{DB: local, Peer: peer.LocalID(), Channel: channel, Mailbox: m, LoopbackOnly: true}
	}
	pc, mobile := config(host, phone), config(phone, host)
	initiator, err := dial(ctx, mobile)
	check(t, err)
	t.Cleanup(initiator.Close)
	if conn, ok := initiator.Tunnel(); ok || conn != nil || initiator.allowed() {
		t.Fatal("access granted before authenticated answer")
	}
	var cursor uint64
	poll := func() [][]byte {
		raw, next, err := pc.Mailbox.Poll(ctx, pc.Channel, cursor, 2)
		check(t, err)
		cursor = next
		return raw
	}
	offers := poll()
	if len(offers) != 1 {
		t.Fatal("offer missing")
	}
	responder, err := Accept(ctx, pc, offers[0])
	check(t, err)
	t.Cleanup(responder.Close)
	kinds := map[string]int{}
	for kinds["candidate"] < 2 {
		for _, raw := range poll() {
			sig, err := crypto.DecodeWire[signaling.SignedSignal](raw)
			check(t, err)
			kinds[sig.Content.Kind]++
			to := responder
			if sig.Content.RecipientDeviceID == "phone" {
				to = initiator
			}
			check(t, to.Handle(raw))
		}
	}
	if kinds["answer"] != 1 {
		t.Fatal(kinds)
	}
	for _, b := range []*Bridge{initiator, responder} {
		select {
		case <-b.Ready():
		case <-b.Done():
			t.Fatal("closed during handshake")
		case <-ctx.Done():
			t.Fatal("timed out")
		}
		pair, err := b.current()
		check(t, err)
		if !pair.local.Addr().IsLoopback() || !pair.remote.Addr().IsLoopback() {
			t.Fatal(pair)
		}
		der := bytes.Clone(b.pc.SCTP().Transport().GetRemoteCertificate())
		check(t, b.service.VerifyHandshakeDTLSFingerprint(b.session, b.remoteRole, der))
		der[0] ^= 1
		if err = b.service.VerifyHandshakeDTLSFingerprint(b.session, b.remoteRole, der); !errors.Is(err, signaling.ErrFingerprint) {
			t.Fatal(err)
		}
	}
	return initiator, responder
}

func TestBridgeLoopback(t *testing.T) {
	initiator, responder := loopbackBridges(t, Dial)
	ctx := initiator.Context()
	if initiator.IsTunnel() || responder.IsTunnel() {
		t.Fatal("scheduler was exposed as a stream")
	}
	msg := scheduler.Message{Version: 1, RequestID: "r", MessageID: "m", Lane: scheduler.Control, Payload: []byte(`{"kind":"ping","nonce":"n","sentAt":"2026-12-27T00:00:00Z"}`)}
	check(t, initiator.Send(msg))
	got, err := responder.Receive(ctx)
	check(t, err)
	check(t, responder.Send(got))
	got, err = initiator.Receive(ctx)
	check(t, err)
	if got.MessageID != msg.MessageID || !bytes.Equal(got.Payload, msg.Payload) {
		t.Fatal(got)
	}
	check(t, responder.cfg.DB.RevokeDevice("phone"))
	select {
	case <-responder.Done():
	case <-time.After(3 * time.Second):
		t.Fatal("revoked peer not closed")
	}
	if responder.pc.ConnectionState() != webrtc.PeerConnectionStateClosed || responder.Send(msg) == nil {
		t.Fatal("sent after revoke")
	}
	initiator.Cancel()
	select {
	case <-initiator.Done():
	case <-time.After(3 * time.Second):
		t.Fatal("canceled peer not closed")
	}
}
