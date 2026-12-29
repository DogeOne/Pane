package server

import (
	"context"
	"crypto/rand"
	"encoding/json/v2"
	"net"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"pane/daemon/internal/p2p"
	"pane/daemon/internal/scheduler"
	"pane/daemon/internal/signaling"
	"pane/daemon/internal/signalrelay"
	"pane/daemon/internal/store"
)

func localSTUN(t *testing.T) string {
	t.Helper()
	conn, err := net.ListenUDP("udp4", &net.UDPAddr{IP: net.IPv4(127, 0, 0, 1)})
	must(t, err)
	done := make(chan struct{})
	go func() {
		defer close(done)
		for {
			var req [20]byte
			n, from, err := conn.ReadFromUDP(req[:])
			if err != nil {
				return
			}
			if n != 20 || !from.IP.IsLoopback() {
				continue
			}
			// Binding success with a MAPPED-ADDRESS of 203.0.113.44:12345.
			req[0], req[3] = 1, 12
			_, _ = conn.WriteToUDP(append(req[:], 0, 1, 0, 8, 0, 1, 0x30, 0x39, 203, 0, 113, 44), from)
		}
	}()
	t.Cleanup(func() { conn.Close(); <-done })
	return "stun:" + conn.LocalAddr().String()
}

func TestRendezvousWorker(t *testing.T) {
	ctx, stop := context.WithTimeout(t.Context(), 20*time.Second)
	defer stop()
	var polls atomic.Int32
	relay := signalrelay.New(signalrelay.Config{})
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Query().Get("wait") == "25" {
			polls.Add(1)
			defer polls.Add(-1)
		}
		relay.ServeHTTP(w, r)
	}))
	defer srv.Close()
	dir := t.TempDir()
	host, a := launch(t, dir)
	defer func() { host.Close() }()
	phone, err := store.Open(filepath.Join(t.TempDir(), "phone.db"), "phone")
	must(t, err)
	defer phone.Close()
	key := make([]byte, 32)
	rand.Read(key)
	hostID := host.db.LocalID()
	must(t, host.db.Pair("phone", phone.Identity().SPKI(), key, time.Now()))
	must(t, phone.Pair(hostID, host.db.Identity().SPKI(), key, time.Now()))
	m, err := signaling.NewMailbox(phone, hostID, srv.URL)
	must(t, err)
	defer m.Close()
	var channel string
	var cursor uint64
	read := func() [][]byte {
		t.Helper()
		ch, err := m.Channel(hostID, time.Now())
		must(t, err)
		if channel != ch {
			channel, cursor = ch, 0
		}
		messages, next, err := m.Poll(ctx, ch, cursor, 1)
		must(t, err)
		cursor = next
		return messages
	}
	announce := func(want string) signaling.Rendezvous {
		t.Helper()
		for ctx.Err() == nil {
			for _, wire := range read() {
				if !strings.Contains(string(wire), signaling.Announce) {
					continue
				}
				c, err := signaling.VerifyRendezvous(phone, hostID, wire)
				must(t, err)
				if c.DeviceID != "phone" || c.HostID != hostID || c.NATType != "unknown" || len(c.Endpoints) != 1 || c.Endpoints[0].Address != want {
					t.Fatal(c)
				}
				return c
			}
		}
		t.Fatal(ctx.Err())
		return signaling.Rendezvous{}
	}
	awaitPoll := func(want bool) {
		t.Helper()
		deadline := time.Now().Add(3 * time.Second)
		for (polls.Load() > 0) != want {
			if time.Now().After(deadline) {
				t.Fatal("poll count", polls.Load(), want)
			}
			time.Sleep(10 * time.Millisecond)
		}
	}
	w := store.WANSettings{Enabled: true, SignalURL: srv.URL, CustomEndpoint: "home.example:44771"}
	_, err = a.UpdateWAN(ctx, w)
	must(t, err)
	first := announce(w.CustomEndpoint)
	awaitPoll(true)
	status, err := a.WANStatus(ctx)
	must(t, err)
	if !status.SignalConnected || status.NATType != "unknown" || !host.remoteAccess().SignalConnected {
		t.Fatal(status)
	}
	query, err := signaling.SignRendezvous(phone, signaling.Rendezvous{Kind: signaling.Query, HostID: hostID, DeviceID: "phone"})
	must(t, err)
	must(t, m.Post(ctx, channel, query))
	second := announce(w.CustomEndpoint)
	if first.Nonce == second.Nonce {
		t.Fatal("cached query reply")
	}
	host.wanMu.Lock()
	trigger(host.signals.changed)
	host.wanMu.Unlock()
	announce(w.CustomEndpoint)
	w.CustomEndpoint = "new.example:443"
	_, err = a.UpdateWAN(ctx, w)
	must(t, err)
	announce(w.CustomEndpoint)
	w.Enabled = false
	_, err = a.UpdateWAN(ctx, w)
	must(t, err)
	awaitPoll(false)
	if r := host.remoteAccess(); r.SignalConnected || r.SignalURL != "" || r.Enabled {
		t.Fatal(r)
	}
	w.Enabled = true
	_, err = a.UpdateWAN(ctx, w)
	must(t, err)
	announce(w.CustomEndpoint)
	w.SignalURL = ""
	_, err = a.UpdateWAN(ctx, w)
	must(t, err)
	awaitPoll(false)
	w.SignalURL = srv.URL
	_, err = a.UpdateWAN(ctx, w)
	must(t, err)
	announce(w.CustomEndpoint)
	awaitPoll(true)
	must(t, host.Close())
	awaitPoll(false)
	host, _ = launch(t, dir)
	announce(w.CustomEndpoint)
	awaitPoll(true)

	// Use the same A1 cursor for the phone's Pion negotiation and its
	// rendezvous traffic, just as the production host does.
	b, err := p2p.Dial(ctx, p2p.Config{DB: phone, Peer: hostID, Mailbox: m, Channel: channel, LoopbackOnly: true})
	must(t, err)
	defer b.Close()
ready:
	for {
		select {
		case <-b.Ready():
			break ready
		case <-b.Done():
			t.Fatal("closed during negotiation")
		default:
			for _, wire := range read() {
				var sig signaling.SignedSignal
				if json.Unmarshal(wire, &sig) == nil && sig.Kind == "signed_signal" && sig.Content.SenderDeviceID == hostID {
					must(t, b.Handle(wire))
				}
			}
		}
	}
	ping := scheduler.Message{Version: 1, MessageID: "m", RequestID: "r", Lane: scheduler.Control, Payload: []byte(`{"kind":"ping","nonce":"ping","sentAt":"2026-12-27T00:00:00Z"}`)}
	must(t, b.Send(ping))
	pong, err := b.Receive(ctx)
	must(t, err)
	if pong.RequestID != "r" || !strings.Contains(string(pong.Payload), `"kind":"pong"`) {
		t.Fatal(string(pong.Payload))
	}
	// A valid transport session grants no access to an unshared directory.
	stat := scheduler.Message{Version: 1, MessageID: "stat", RequestID: "denied", Lane: scheduler.Control,
		Payload: []byte(`{"kind":"stat","target":{"shareId":"unshared","relativePath":"secret.txt"}}`)}
	must(t, b.Send(stat))
	denied, err := b.Receive(ctx)
	must(t, err)
	if denied.RequestID != "denied" || !strings.Contains(string(denied.Payload), `"kind":"file_error"`) {
		t.Fatal(string(denied.Payload))
	}
	must(t, host.db.RevokeDevice("phone"))
	awaitPoll(false)
	select {
	case <-b.Done():
	case <-time.After(5 * time.Second):
		t.Fatal("remote did not close after revoke")
	}
}
