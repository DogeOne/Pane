package pairing

import (
	"bytes"
	"context"
	"crypto/ed25519"
	"encoding/base64"
	"encoding/hex"
	"errors"
	"io"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"connect/daemon/internal/crypto"
	"connect/daemon/internal/store"
	"connect/daemon/internal/transport/mtls"
)

func check(t *testing.T, err error) {
	t.Helper()
	if err != nil {
		t.Fatal(err)
	}
}

func setup(t *testing.T) (*Host, *crypto.Identity, string) {
	t.Helper()
	path := filepath.Join(t.TempDir(), "connect.db")
	db, err := store.Open(path, "pc")
	check(t, err)
	t.Cleanup(func() { db.Close() })
	key, err := crypto.NewIdentity()
	check(t, err)
	return NewHost(db), key, path
}

func post[T, U any](t *testing.T, client *http.Client, url string, headers http.Header, payload T) (U, http.Header) {
	t.Helper()
	id := crypto.Nonce()
	wire, err := crypto.Canonical(envelope[T]{1, crypto.Nonce(), id, "control", payload})
	check(t, err)
	req, err := http.NewRequest(http.MethodPost, url, bytes.NewReader(wire))
	check(t, err)
	req.Header = headers
	res, err := client.Do(req)
	check(t, err)
	defer res.Body.Close()
	if res.StatusCode != 200 || res.ProtoMajor != 2 {
		t.Fatal(res.Status, res.Proto)
	}
	data, err := io.ReadAll(res.Body)
	check(t, err)
	reply, err := crypto.DecodeWire[envelope[U]](data)
	check(t, err)
	if reply.RequestID != id || !crypto.ValidID(reply.MessageID) || reply.Version != 1 || reply.Lane != "control" {
		t.Fatal("bad envelope")
	}
	return reply.Payload, res.Header
}

func TestOfflineLANPairingAndRawSQLiteScan(t *testing.T) {
	h, key, path := setup(t)
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	check(t, err)
	invite, err := h.CreateInvite(listener.Addr().String())
	check(t, err)
	wire, err := crypto.Canonical(invite)
	check(t, err)
	scanned, err := crypto.DecodeWire[Invite](wire)
	check(t, err)
	phone, err := NewPhone("phone", key, scanned, time.Now())
	check(t, err)
	comparison := make(chan Comparison, 1)
	server, err := h.LANServer(func(ctx context.Context, display Comparison) (bool, bool) {
		if _, err := h.db.Peer("phone"); !errors.Is(err, store.ErrInactive) {
			t.Error("phone paired before host approval")
		}
		select {
		case shown := <-comparison:
			return shown == display, true
		case <-ctx.Done():
			return false, false
		}
	})
	check(t, err)
	done := make(chan error, 1)
	go func() { done <- server.ServeTLS(listener, "", "") }()
	defer func() {
		server.Close()
		if err := <-done; !errors.Is(err, http.ErrServerClosed) {
			t.Error(err)
		}
	}()
	cfg, err := mtls.ClientTLSConfig(key, scanned.HostKeyFingerprint)
	check(t, err)
	client := &http.Client{Timeout: 5 * time.Second, Transport: &http.Transport{TLSClientConfig: cfg, ForceAttemptHTTP2: true}}
	defer client.CloseIdleConnections()
	base := "https://" + listener.Addr().String()
	header := make(http.Header)
	header.Set("Connect-Phone-Id", "phone")
	header.Set("Connect-Phone-Nonce", phone.Nonce())
	c, hdr := post[Invite, Challenge](t, client, base+"/pair/challenge", header, scanned)
	response, view, err := phone.Respond(c, hdr.Get("Connect-Host-Signature"), time.Now())
	check(t, err)
	if !regexp.MustCompile(`^[0-9]{6}$`).MatchString(view.SAS) {
		t.Fatal("invalid SAS")
	}
	digest, err := crypto.Digest(response)
	check(t, err)
	if digest != view.TranscriptDigest {
		t.Fatal("transcript mismatch")
	}
	deny := func(c *http.Client, msg any) {
		t.Helper()
		raw, err := crypto.Canonical(msg)
		check(t, err)
		res, err := c.Post(base+"/pair/response", "application/json", bytes.NewReader(raw))
		check(t, err)
		res.Body.Close()
		if res.StatusCode != http.StatusForbidden {
			t.Fatal("unexpected pairing response", res.Status)
		}
	}
	// A confirmation sent by a peer cannot approve itself. A different TLS
	// identity cannot submit even a fully signed copy of this response.
	deny(client, envelope[Confirmation]{1, "m", "r", "control", view.confirmed()})
	deny(client, envelope[Response]{2, "m", "r", "control", response})
	deny(client, envelope[Response]{1, "m", "r", "playback", response})
	otherKey, err := crypto.NewIdentity()
	check(t, err)
	otherCfg, err := mtls.ClientTLSConfig(otherKey, scanned.HostKeyFingerprint)
	check(t, err)
	other := &http.Client{Timeout: 5 * time.Second, Transport: &http.Transport{TLSClientConfig: otherCfg, ForceAttemptHTTP2: true}}
	defer other.CloseIdleConnections()
	deny(other, envelope[Response]{1, "m", "r", "control", response})
	comparison <- view
	confirm, _ := post[Response, Confirmation](t, client, base+"/pair/response", make(http.Header), response)
	wrong := confirm
	wrong.HostConfirmed = false
	if _, err := phone.Finish(wrong, time.Now()); err == nil {
		t.Fatal("ignored host decision")
	}
	secret, err := phone.Finish(confirm, time.Now())
	check(t, err)
	stored, err := h.db.PairingKey("phone")
	check(t, err)
	if len(secret) != 32 || !bytes.Equal(secret, stored) || bytes.Contains(wire, secret) {
		t.Fatal("key agreement mismatch")
	}
	peer, err := h.db.Peer("phone")
	check(t, err)
	if peer.Fingerprint != key.Fingerprint() || !bytes.Equal(peer.SPKI, key.SPKI()) {
		t.Fatal("phone pin mismatch")
	}
	t.Log("loopback TLS 1.3 / HTTP/2, both SAS displays and 32-byte shared key matched")
	cert, err := h.db.Identity().MTLSCertificate()
	check(t, err)
	private := cert.PrivateKey.(ed25519.PrivateKey)
	scan := func(file string) {
		t.Helper()
		data, err := os.ReadFile(file)
		check(t, err)
		if len(data) == 0 {
			t.Fatal("empty database artifact")
		}
		for _, raw := range [][]byte{private, private.Seed(), secret} {
			for _, pattern := range [][]byte{raw, []byte(hex.EncodeToString(raw)), []byte(crypto.Encode(raw)), []byte(base64.StdEncoding.EncodeToString(raw))} {
				if bytes.Contains(data, pattern) {
					t.Fatal("plaintext private material on disk")
				}
			}
		}
	}
	scan(path + "-wal")
	scan(path)
	check(t, h.db.Close())
	scan(path)
	contents, err := os.ReadFile(path)
	check(t, err)
	if !bytes.Contains(contents, key.SPKI()) || !bytes.Contains(contents, h.db.Identity().SPKI()) {
		t.Fatal("missing public-key positive controls")
	}
	reopened, err := store.Open(path, "pc")
	check(t, err)
	defer reopened.Close()
	keyAgain, err := reopened.PairingKey("phone")
	check(t, err)
	if !bytes.Equal(keyAgain, secret) || reopened.Identity().Fingerprint() != scanned.HostKeyFingerprint {
		t.Fatal("identity or key failed to persist")
	}
	t.Log("SQLite and WAL scanned, public SPKIs present after checkpoint, zero plaintext private key, seed or pairing secret matches")
}

func TestExpiredUnknownReusedAndConcurrentQR(t *testing.T) {
	h, key, _ := setup(t)
	now := time.Now()
	h.now = func() time.Time { return now }
	i, err := h.CreateInvite()
	check(t, err)
	try := func(inv Invite) error {
		_, _, err := h.Challenge(inv, "phone", crypto.Nonce(), key.SPKI())
		return err
	}
	unknown := i
	unknown.InviteToken = crypto.Nonce()
	if !errors.Is(try(unknown), ErrInvite) {
		t.Fatal("unknown token")
	}
	now = now.Add(lifetime)
	if !errors.Is(try(i), ErrInvite) {
		t.Fatal("expired token")
	}
	i, err = h.CreateInvite()
	check(t, err)
	altered := i
	altered.LANHints = []string{"other"}
	if !errors.Is(try(altered), ErrInvite) {
		t.Fatal("changed QR")
	}
	i, err = h.CreateInvite()
	check(t, err)
	var successes atomic.Int32
	var wg sync.WaitGroup
	for range 16 {
		wg.Go(func() {
			if err := try(i); err == nil {
				successes.Add(1)
			} else if !errors.Is(err, ErrInvite) {
				t.Error(err)
			}
		})
	}
	wg.Wait()
	if successes.Load() != 1 || !errors.Is(try(i), ErrInvite) {
		t.Fatal("invite reuse")
	}
	for range 32 {
		_ = try(i)
	}
	if !errors.Is(try(i), ErrLimited) {
		t.Fatal("missing rate limit")
	}
}

func TestUnknownInviteFloodDoesNotBlockValidQR(t *testing.T) {
	h, key, _ := setup(t)
	now := time.Now()
	h.now = func() time.Time { return now }
	first, err := h.CreateInvite()
	check(t, err)
	second, err := h.CreateInvite()
	check(t, err)
	try := func(i Invite) error {
		_, _, err := h.Challenge(i, "phone", crypto.Nonce(), key.SPKI())
		return err
	}
	for i := range 100 {
		invalid := first
		invalid.InviteToken = crypto.Nonce()
		if i%2 == 1 {
			invalid.InviteToken = "bad"
		}
		want := ErrInvite
		if i >= 32 {
			want = ErrLimited
		}
		if err := try(invalid); !errors.Is(err, want) {
			t.Fatalf("unknown attempt %d: %v", i, err)
		}
	}
	check(t, try(first))
	if err := try(first); err == nil {
		t.Fatal("consumed token could be reused")
	}
	check(t, try(second))
	now = now.Add(time.Minute)
	if err := try(second); !errors.Is(err, ErrInvite) {
		t.Fatal("miss limit did not reset", err)
	}
}

func start(t *testing.T, h *Host, key *crypto.Identity, id string) (*Phone, Challenge, string) {
	t.Helper()
	i, err := h.CreateInvite()
	check(t, err)
	p, err := NewPhone(id, key, i, h.now())
	check(t, err)
	c, proof, err := h.Challenge(i, id, p.Nonce(), key.SPKI())
	check(t, err)
	return p, c, proof
}

func TestMutualProofDigestRoleAndExpiry(t *testing.T) {
	h, key, _ := setup(t)
	now := time.Now()
	h.now = func() time.Time { return now }
	p, c, proof := start(t, h, key, "phone")
	for _, change := range []func(*Challenge){
		func(v *Challenge) { v.InviteDigest = strings.Repeat("0", 64) },
		func(v *Challenge) { v.HostIdentityKey = crypto.Encode(key.SPKI()) },
		func(v *Challenge) { v.PhoneNonce = crypto.Nonce() },
		func(v *Challenge) { v.ExpiresAt = now.UTC().Format(time.RFC3339Nano) },
	} {
		wrong := c
		change(&wrong)
		raw, err := crypto.Canonical(wrong)
		check(t, err)
		if _, _, err = p.Respond(wrong, h.db.Identity().Sign(roleProof("host", raw)), now); err == nil {
			t.Fatal("accepted incorrect challenge")
		}
	}
	if _, _, err := p.Respond(c, key.Sign(nil), now); !errors.Is(err, ErrSignature) {
		t.Fatal("invalid host proof")
	}
	r, _, err := p.Respond(c, proof, now)
	check(t, err)
	bad := r
	bad.Challenge.InviteDigest = strings.Repeat("0", 64)
	if _, err = h.VerifyResponse(bad); !errors.Is(err, ErrChallenge) {
		t.Fatal("changed invite digest")
	}
	bad = r
	data, err := crypto.Canonical(c)
	check(t, err)
	bad.PhoneSignature = key.Sign(roleProof("host", data))
	if _, err = h.VerifyResponse(bad); !errors.Is(err, ErrSignature) {
		t.Fatal("wrong role accepted")
	}
	bad = r
	bad.HostSignature = bad.PhoneSignature
	if _, err = h.VerifyResponse(bad); !errors.Is(err, ErrSignature) {
		t.Fatal("host signature accepted")
	}
	now = now.Add(lifetime)
	if _, err = h.VerifyResponse(r); !errors.Is(err, ErrChallenge) {
		t.Fatal("expired challenge")
	}
}

func TestExplicitLocalConfirmationAndIndependentSecrets(t *testing.T) {
	h, key, _ := setup(t)
	now := time.Now()
	h.now = func() time.Time { return now }
	run := func(id string, k *crypto.Identity) (*Phone, Comparison) {
		t.Helper()
		p, c, proof := start(t, h, k, id)
		r, want, err := p.Respond(c, proof, now)
		check(t, err)
		display, err := h.VerifyResponse(r)
		check(t, err)
		if display != want {
			t.Fatal("views differ")
		}
		if _, err = h.VerifyResponse(r); err == nil {
			t.Fatal("response replay")
		}
		return p, display
	}
	for _, decision := range [][2]bool{{false, true}, {true, false}} {
		_, display := run("a", key)
		if _, err := h.Confirm(display, decision[0], decision[1]); !errors.Is(err, ErrApproval) {
			t.Fatal("bypassed refusal")
		}
		if _, err := h.Confirm(display, true, true); err == nil {
			t.Fatal("reused refused challenge")
		}
	}
	_, display := run("a", key)
	now = now.Add(lifetime)
	if _, err := h.Confirm(display, true, true); err == nil {
		t.Fatal("expired confirmation")
	}
	if _, err := h.Confirm(Comparison{}, true, true); err == nil {
		t.Fatal("unverified confirmation")
	}
	if _, err := h.db.Peer("a"); !errors.Is(err, store.ErrInactive) {
		t.Fatal(err)
	}
	pair := func(id string, k *crypto.Identity) []byte {
		p, view := run(id, k)
		bad := view
		bad.SAS = "invalid"
		if _, err := h.Confirm(bad, true, true); err == nil {
			t.Fatal("SAS substitution")
		}
		c, err := h.Confirm(view, true, true)
		check(t, err)
		if _, err = h.Confirm(view, true, true); err == nil {
			t.Fatal("confirmation replay")
		}
		secret, err := p.Finish(c, now)
		check(t, err)
		return secret
	}
	other, err := crypto.NewIdentity()
	check(t, err)
	if bytes.Equal(pair("a", key), pair("b", other)) {
		t.Fatal("reused secret")
	}
}
