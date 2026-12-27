package mtls

import (
	"bytes"
	"crypto/tls"
	"database/sql"
	"errors"
	"io"
	"net"
	"net/http"
	"path/filepath"
	"sync/atomic"
	"testing"
	"time"

	"connect/daemon/internal/crypto"
	"connect/daemon/internal/pairing"
	"connect/daemon/internal/signaling"
	"connect/daemon/internal/store"
	"connect/daemon/internal/store/storetest"
)

func check(t *testing.T, err error) {
	t.Helper()
	if err != nil {
		t.Fatal(err)
	}
}

type fixture struct {
	db         *store.Store
	srv        *Server
	path, addr string
	calls      atomic.Int32
	started    chan string
	stopped    chan struct{}
}

func start(t *testing.T) *fixture {
	t.Helper()
	f := &fixture{
		path:    filepath.Join(t.TempDir(), "connect.db"),
		started: make(chan string, 10), stopped: make(chan struct{}, 10),
	}
	db, err := store.Open(f.path, "pc")
	check(t, err)
	f.db = db
	t.Cleanup(func() { db.Close() })
	handler := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		f.calls.Add(1)
		b, ok := Peer(r.Context())
		if !ok || b.Kind != "mtls_binding" || !b.MutualVerification || b.PairedIdentityFingerprint != b.PeerCertificateKeyFingerprint ||
			b.PeerCertificateKeyFingerprint != crypto.SHA256(r.TLS.PeerCertificates[0].RawSubjectPublicKeyInfo) ||
			r.TLS.Version != tls.VersionTLS13 || r.TLS.NegotiatedProtocol != "h2" || r.ProtoMajor != 2 {
			t.Error("unverified binding")
			return
		}
		if r.URL.Path == "/transfer" {
			f.started <- r.RemoteAddr
			w.Header().Set("Content-Length", "1048576")
			w.Write([]byte("first"))
			w.(http.Flusher).Flush()
			<-r.Context().Done()
			f.stopped <- struct{}{}
			return
		}
		io.WriteString(w, b.DeviceID)
	})
	f.srv, err = NewServer(db, handler)
	check(t, err)
	l, err := net.Listen("tcp", "127.0.0.1:0")
	check(t, err)
	f.addr = l.Addr().String()
	done := make(chan error, 1)
	go func() { done <- f.srv.Serve(l) }()
	t.Cleanup(func() {
		f.srv.Close()
		if err := <-done; !errors.Is(err, http.ErrServerClosed) {
			t.Error(err)
		}
	})
	return f
}

func (f *fixture) pair(t *testing.T, id string) (*crypto.Identity, []byte) {
	t.Helper()
	host := pairing.NewHost(f.db)
	invite, err := host.CreateInvite()
	check(t, err)
	key, err := crypto.NewIdentity()
	check(t, err)
	p, err := pairing.NewPhone(id, key, invite, time.Now())
	check(t, err)
	c, proof, err := host.Challenge(invite, id, p.Nonce(), key.SPKI())
	check(t, err)
	r, phoneView, err := p.Respond(c, proof, time.Now())
	check(t, err)
	pcView, err := host.VerifyResponse(r)
	check(t, err)
	confirmed, err := host.Confirm(pcView, phoneView == pcView, true)
	check(t, err)
	secret, err := p.Finish(confirmed, time.Now())
	check(t, err)
	return key, secret
}

func client(t *testing.T, cfg *tls.Config) *http.Client {
	t.Helper()
	c := &http.Client{
		Transport: &http.Transport{TLSClientConfig: cfg, ForceAttemptHTTP2: true},
		Timeout:   10 * time.Second,
	}
	t.Cleanup(c.CloseIdleConnections)
	return c
}

func (f *fixture) expectDenied(t *testing.T, c *http.Client) error {
	t.Helper()
	before := f.calls.Load()
	res, err := c.Get("https://" + f.addr + "/")
	if res != nil {
		res.Body.Close()
		t.Fatal("unauthorized peer received HTTP response")
	}
	if err == nil || f.calls.Load() != before {
		t.Fatal("unauthorized request reached business handler")
	}
	return err
}

func (f *fixture) expectDevice(t *testing.T, c *http.Client, id string) {
	t.Helper()
	res, err := c.Get("https://" + f.addr + "/")
	check(t, err)
	defer res.Body.Close()
	b, err := io.ReadAll(res.Body)
	check(t, err)
	if string(b) != id || res.ProtoMajor != 2 || res.TLS.Version != tls.VersionTLS13 {
		t.Fatal("wrong identity or protocol")
	}
}

func TestHandshakeRejectsUnknownMissingMismatchedAndChangedHostKey(t *testing.T) {
	f := start(t)
	key, _ := f.pair(t, "phone")
	unknown, err := crypto.NewIdentity()
	check(t, err)
	pin := f.db.Identity().Fingerprint()
	bad, err := ClientTLSConfig(unknown, pin)
	check(t, err)
	f.expectDenied(t, client(t, bad))
	missing := bad.Clone()
	missing.GetClientCertificate = nil
	f.expectDenied(t, client(t, missing))
	trusted, err := ClientTLSConfig(key, pin)
	check(t, err)
	mismatch := trusted.Clone()
	trustedCert, err := trusted.GetClientCertificate(nil)
	check(t, err)
	badCert, err := bad.GetClientCertificate(nil)
	check(t, err)
	mismatch.GetClientCertificate = nil
	mismatch.Certificates = []tls.Certificate{*trustedCert}
	mismatch.Certificates[0].PrivateKey = badCert.PrivateKey
	f.expectDenied(t, client(t, mismatch))
	changed, err := ClientTLSConfig(key, unknown.Fingerprint())
	check(t, err)
	if err = f.expectDenied(t, client(t, changed)); !errors.Is(err, ErrHostKeyChanged) {
		t.Fatal("missing re-pair indication", err)
	}
	old := trusted.Clone()
	old.MinVersion = tls.VersionTLS12
	old.MaxVersion = tls.VersionTLS12
	f.expectDenied(t, client(t, old))
	http1 := trusted.Clone()
	http1.NextProtos = []string{"http/1.1"}
	protocols := new(http.Protocols)
	protocols.SetHTTP1(true)
	f.expectDenied(t, &http.Client{Transport: &http.Transport{TLSClientConfig: http1, Protocols: protocols}, Timeout: 5 * time.Second})
	if f.calls.Load() != 0 {
		t.Fatal("pre-auth handler invocation")
	}
	t.Log("0 HTTP responses and 0 handler calls for unknown, missing or wrong key, changed host pin, TLS 1.2 and HTTP/1.1")
	f.expectDevice(t, client(t, trusted), "phone")
	// A reissued leaf with the same paired key is valid.
	renewed, err := ClientTLSConfig(key, pin)
	check(t, err)
	next, err := renewed.GetClientCertificate(nil)
	check(t, err)
	if bytes.Equal(next.Certificate[0], trustedCert.Certificate[0]) {
		t.Fatal("same leaf")
	}
	f.expectDevice(t, client(t, renewed), "phone")
}

func (f *fixture) expectRejectedHandshake(t *testing.T, cfg *tls.Config) {
	t.Helper()
	// A TLS 1.3 client may finish its side before the server verifies
	// the client certificate. No HTTP/2 SETTINGS may follow.
	var timeout net.Error
	raw, err := tls.DialWithDialer(&net.Dialer{Timeout: 3 * time.Second}, "tcp", f.addr, cfg.Clone())
	if err != nil {
		if errors.As(err, &timeout) && timeout.Timeout() {
			t.Fatal("timed out waiting for handshake rejection", err)
		}
		return
	}
	defer raw.Close()
	check(t, raw.SetReadDeadline(time.Now().Add(3*time.Second)))
	n, err := raw.Read(make([]byte, 9))
	if n != 0 || err == nil || (errors.As(err, &timeout) && timeout.Timeout()) {
		t.Fatal("server failed to reject during handshake", n, err)
	}
}

func TestTamperedBindingBlocksNewHandshakesAndExistingStreams(t *testing.T) {
	for _, change := range []string{"replace SPKI and hash", "corrupt seal", "machine scope", "missing approval", "invalid approval"} {
		t.Run(change, func(t *testing.T) {
			f := start(t)
			key, _ := f.pair(t, "phone")
			pin := f.db.Identity().Fingerprint()
			cfg, err := ClientTLSConfig(key, pin)
			check(t, err)
			existing := client(t, cfg)
			f.expectDevice(t, existing, "phone")
			db, err := sql.Open("sqlite", f.path)
			check(t, err)
			defer db.Close()
			switch change {
			case "replace SPKI and hash":
				key, err = crypto.NewIdentity()
				check(t, err)
				_, err = db.Exec("UPDATE devices SET public_spki=?,fingerprint=?", key.SPKI(), key.Fingerprint())
			case "corrupt seal":
				_, err = db.Exec("UPDATE devices SET sealed_secret=zeroblob(80)")
			case "machine scope":
				sealed := storetest.MachineSeal(t, "pair/pc/"+pin+"/phone/"+key.Fingerprint())
				_, err = db.Exec("UPDATE devices SET sealed_secret=?", sealed)
			case "missing approval":
				_, err = db.Exec("UPDATE devices SET approval=''")
			case "invalid approval":
				_, err = db.Exec("UPDATE devices SET approval=?", key.Sign(nil))
			}
			check(t, err)
			changed, err := ClientTLSConfig(key, pin)
			check(t, err)
			f.expectRejectedHandshake(t, changed)
			f.expectDenied(t, client(t, changed))
			f.expectDenied(t, existing)
		})
	}
}

func TestImmediateRevocationStopsStreamsSocketsAndChannels(t *testing.T) {
	f := start(t)
	phone, secret := f.pair(t, "phone")
	other, _ := f.pair(t, "other")
	pin := f.db.Identity().Fingerprint()
	active, err := ClientTLSConfig(phone, pin)
	check(t, err)
	otherCfg, err := ClientTLSConfig(other, pin)
	check(t, err)
	one, two, unaffected := client(t, active), client(t, active.Clone()), client(t, otherCfg)
	f.expectDevice(t, unaffected, "other")
	// Keep this revocation check away from wall-clock rollover. The channel
	// tests exercise exact transitions with a controlled clock.
	const interval = 1 << 30
	channels, err := signaling.NewChannels(f.db, interval)
	check(t, err)
	var ids []string
	bucket := time.Now().Unix() / interval
	for b := bucket - 1; b <= bucket+1; b++ {
		ch, err := signaling.DeriveChannel(secret, "pc", "phone", interval, b)
		check(t, err)
		if _, err = channels.Resolve(ch.ChannelID); err != nil {
			t.Fatal(err)
		}
		ids = append(ids, ch.ChannelID)
	}
	var bodies []io.ReadCloser
	var sockets []string
	for _, c := range []*http.Client{one, one, two} {
		res, err := c.Get("https://" + f.addr + "/transfer")
		check(t, err)
		bodies = append(bodies, res.Body)
		first := make([]byte, 5)
		_, err = io.ReadFull(res.Body, first)
		check(t, err)
		if string(first) != "first" {
			t.Fatal("bad initial data")
		}
		sockets = append(sockets, <-f.started)
	}
	if sockets[0] != sockets[1] || sockets[1] == sockets[2] {
		t.Fatal("expected two connections and one multiplexed pair")
	}
	// An extra idle connection must be closed even without an HTTP request.
	idle, err := tls.DialWithDialer(&net.Dialer{Timeout: 3 * time.Second}, "tcp", f.addr, active.Clone())
	check(t, err)
	defer idle.Close()
	check(t, idle.SetDeadline(time.Now().Add(3*time.Second)))
	// First HTTP/2 settings frame proves server-side handshake completion.
	_, err = io.ReadFull(idle, make([]byte, 9))
	check(t, err)
	check(t, f.srv.RevokeDevice("phone"))
	for _, body := range bodies {
		select {
		case <-f.stopped:
		case <-time.After(2 * time.Second):
			t.Fatal("request not canceled")
		}
		b, err := io.ReadAll(body)
		body.Close()
		if err == nil || len(b) > 0 {
			t.Fatal("transfer continued after revoke")
		}
	}
	_, err = io.Copy(io.Discard, idle)
	var netErr net.Error
	if errors.As(err, &netErr) && netErr.Timeout() {
		t.Fatal("idle socket remained open")
	}
	for _, id := range ids {
		if _, err = channels.Resolve(id); err == nil {
			t.Fatal("channel survived revoke")
		}
	}
	f.expectDenied(t, one)
	f.expectDenied(t, two)
	f.expectDenied(t, client(t, active.Clone()))
	f.expectDevice(t, unaffected, "other")
	reopened, err := store.Open(f.path, "pc")
	check(t, err)
	defer reopened.Close()
	if _, err = reopened.Peer("phone"); !errors.Is(err, store.ErrInactive) {
		t.Fatal(err)
	}
	if _, err = reopened.PairingKey("phone"); !errors.Is(err, store.ErrInactive) {
		t.Fatal(err)
	}
	t.Log("3 streams canceled on 2 connections, idle socket closed, 3 channels and old credentials rejected, second device still active")
}
