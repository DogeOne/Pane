package signaling

import (
	"bytes"
	"database/sql"
	"errors"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"connect/daemon/internal/crypto"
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
	pc, phone                     *Service
	now                           time.Time
	dir                           string
	key                           []byte
	offer, answer, extra          Fingerprint
	offerDER, answerDER, extraDER []byte
}

func (f *fixture) open(t *testing.T, id string) *Service {
	t.Helper()
	db, err := store.Open(filepath.Join(f.dir, id+".db"), id)
	check(t, err)
	t.Cleanup(func() { db.Close() })
	s := NewService(db)
	s.now = func() time.Time { return f.now }
	return s
}

func setup(t *testing.T) *fixture {
	t.Helper()
	f := &fixture{dir: t.TempDir(), now: time.Now().UTC().Truncate(time.Second), key: make([]byte, 32)}
	for i := range f.key {
		f.key[i] = byte(i)
	}
	f.pc, f.phone = f.open(t, "pc"), f.open(t, "phone")
	check(t, f.pc.db.Pair("phone", f.phone.db.Identity().SPKI(), f.key, f.now))
	check(t, f.phone.db.Pair("pc", f.pc.db.Identity().SPKI(), f.key, f.now))
	makeCert := func() (Fingerprint, []byte) {
		cert, fp, err := crypto.DTLSCertificate()
		check(t, err)
		return Fingerprint{"sha-256", fp}, cert.Certificate[0]
	}
	f.offer, f.offerDER = makeCert()
	f.answer, f.answerDER = makeCert()
	f.extra, f.extraDER = makeCert()
	return f
}

func attr(fp Fingerprint) string {
	var parts []string
	for i := 0; i < len(fp.Value); i += 2 {
		parts = append(parts, strings.ToUpper(fp.Value[i:i+2]))
	}
	return "a=fingerprint:" + fp.Algorithm + " " + strings.Join(parts, ":") + "\r\n"
}

func (f *fixture) base(kind string) Content {
	return Content{Kind: kind, SenderDeviceID: "phone", RecipientDeviceID: "pc", SenderRole: Initiator, RecipientRole: Responder,
		SessionID: "session", Nonce: crypto.Nonce(), OfferNonce: crypto.Nonce(),
		IssuedAt: f.now.Format(time.RFC3339), ExpiresAt: f.now.Add(time.Minute).Format(time.RFC3339),
		DTLSFingerprints: []Fingerprint{f.offer, f.extra}}
}

const (
	sessionHeader = "v=0\r\no=- 123 1 IN IP4 127.0.0.1\r\ns=-\r\nt=0 0\r\n"
	dataMedia     = "m=application 9 UDP/DTLS/SCTP webrtc-datachannel\r\nc=IN IP4 0.0.0.0\r\na=mid:data\r\na=sctp-port:5000\r\n"
	audioMedia    = "m=audio 9 UDP/TLS/RTP/SAVPF 111\r\nc=IN IP4 0.0.0.0\r\na=mid:audio\r\na=rtpmap:111 opus/48000/2\r\n"
)

func (f *fixture) offerContent() Content {
	c := f.base("offer")
	c.SDP = sessionHeader + attr(f.extra) + dataMedia + attr(f.offer) + audioMedia + attr(f.offer)
	return c
}

func reverse(c *Content, fp Fingerprint) {
	c.SenderRole, c.RecipientRole = Responder, Initiator
	c.SenderDeviceID, c.RecipientDeviceID = "pc", "phone"
	c.DTLSFingerprints = []Fingerprint{fp}
}

func digest(t *testing.T, v any) string {
	t.Helper()
	d, err := crypto.Digest(v)
	check(t, err)
	return d
}

func (f *fixture) answerContent(t *testing.T, o SignedSignal) Content {
	a := f.base("answer")
	reverse(&a, f.answer)
	a.OfferDigest = digest(t, o)
	a.OfferNonce = o.Content.OfferNonce
	a.AnswerNonce = crypto.Nonce()
	a.SDP = sessionHeader + attr(f.answer) + dataMedia + audioMedia
	return a
}

func (f *fixture) candidateContent(t *testing.T, o, a SignedSignal) Content {
	c := f.base("candidate")
	c.DTLSFingerprints = o.Content.DTLSFingerprints
	c.OfferDigest, c.AnswerDigest = digest(t, o), digest(t, a)
	c.OfferNonce, c.AnswerNonce = o.Content.OfferNonce, a.Content.AnswerNonce
	c.Candidate = "candidate:9 1 udp 1234 192.0.2.4 12345 typ host"
	c.SDPMid = "data"
	c.SDPMLineIndex = new(int64)
	return c
}

func wire(t *testing.T, s SignedSignal) []byte {
	t.Helper()
	data, err := crypto.Canonical(s)
	check(t, err)
	return data
}

// Make correctly signed malformed messages without passing through Sign's
// outbound validation. This exercises the inbound boundary independently.
func signed(t *testing.T, signer *Service, c Content) SignedSignal {
	t.Helper()
	b, err := crypto.Canonical(c)
	check(t, err)
	return SignedSignal{"signed_signal", c, signer.db.Identity().Sign(b)}
}

func send(t *testing.T, from, to *Service, c Content) SignedSignal {
	t.Helper()
	sig, err := from.Sign(c)
	check(t, err)
	got, err := to.Verify(from.db.LocalID(), wire(t, sig))
	check(t, err)
	if digest(t, got) != digest(t, sig.Content) {
		t.Fatal("content changed")
	}
	return sig
}

func reject(t *testing.T, from, to *Service, c Content, want error) {
	t.Helper()
	_, err := to.Verify(from.db.LocalID(), wire(t, signed(t, from, c)))
	if !errors.Is(err, want) {
		t.Fatalf("%s: got %v, want %v", c.Kind, err, want)
	}
}

func TestOfferAnswerCandidateReplayAcrossRestart(t *testing.T) {
	f := setup(t)
	o := send(t, f.phone, f.pc, f.offerContent())
	a := send(t, f.pc, f.phone, f.answerContent(t, o))
	c := send(t, f.phone, f.pc, f.candidateContent(t, o, a))
	checkReplay := func() {
		for _, s := range []SignedSignal{o, a, c} {
			to := f.pc
			if s.Content.RecipientDeviceID == "phone" {
				to = f.phone
			}
			if _, err := to.Verify(s.Content.SenderDeviceID, wire(t, s)); !errors.Is(err, store.ErrReplay) {
				t.Fatalf("%s replay: %v", s.Content.Kind, err)
			}
		}
	}
	checkReplay()
	check(t, f.pc.db.Close())
	check(t, f.phone.db.Close())
	f.pc, f.phone = f.open(t, "pc"), f.open(t, "phone")
	checkReplay()
	t.Log("both SQLite stores reopened and all three replays rejected by persisted sender/nonce")
	reject(t, f.phone, f.pc, f.candidateContent(t, o, a), ErrSession)
	f.now = f.now.Add(time.Minute)
	if seen, err := f.pc.db.Seen("phone", o.Content.Nonce, f.now); err != nil || !seen {
		t.Fatal("missing skew retention", err)
	}
	if _, err := f.pc.Verify("phone", wire(t, o)); !errors.Is(err, ErrLifetime) {
		t.Fatal(err)
	}
}

func TestSignedContentIdentityLifetimeAndWire(t *testing.T) {
	f := setup(t)
	c := f.offerContent()
	sig := signed(t, f.phone, c)
	altered := sig
	altered.Content.SDP += "a=mid:changed\r\n"
	if _, err := f.pc.Verify("phone", wire(t, altered)); !errors.Is(err, ErrSignature) {
		t.Fatal("tampered SDP", err)
	}
	altered = sig
	altered.Signature = f.pc.db.Identity().Sign(nil)
	if _, err := f.pc.Verify("phone", wire(t, altered)); !errors.Is(err, ErrSignature) {
		t.Fatal("wrong signature", err)
	}
	invalid := wire(t, sig)
	for _, bad := range []string{
		strings.Replace(string(invalid), `"kind":"offer"`, `"kind":"offer","kind":"offer"`, 1),
		strings.Replace(string(invalid), `"kind":"offer"`, `"kind":"offer","answerNonce":""`, 1),
		strings.Replace(string(invalid), `"kind":"offer"`, `"kind":"offer","unknown":1`, 1),
		strings.Replace(string(invalid), `"nonce":`, `"Nonce":`, 1),
		strings.Replace(string(invalid), `"signed_signal"`, `"channel"`, 1),
	} {
		if _, err := f.pc.Verify("phone", []byte(bad)); !errors.Is(err, crypto.ErrWire) {
			t.Fatal("accepted malformed signal", err)
		}
	}
	if _, err := f.pc.Verify("other", invalid); !errors.Is(err, ErrDirection) {
		t.Fatal(err)
	}
	changed := c
	changed.SenderDeviceID = "other"
	if _, err := f.pc.Verify("other", wire(t, signed(t, f.phone, changed))); !errors.Is(err, store.ErrInactive) {
		t.Fatal(err)
	}
	changed = c
	changed.RecipientDeviceID = "other"
	reject(t, f.phone, f.pc, changed, ErrDirection)
	changed = c
	changed.RecipientRole = Initiator
	reject(t, f.phone, f.pc, changed, ErrDirection)
	changed = c
	changed.Nonce = "short"
	reject(t, f.phone, f.pc, changed, crypto.ErrWire)
	for _, times := range [][2]int{{-60, 0}, {11, 20}, {0, 121}, {1, 1}, {10, 5}} {
		changed = c
		changed.IssuedAt = f.now.Add(time.Duration(times[0]) * time.Second).Format(time.RFC3339)
		changed.ExpiresAt = f.now.Add(time.Duration(times[1]) * time.Second).Format(time.RFC3339)
		reject(t, f.phone, f.pc, changed, ErrLifetime)
	}
	changed = c
	changed.IssuedAt = strings.TrimSuffix(c.IssuedAt, "Z") + "+00:00"
	reject(t, f.phone, f.pc, changed, ErrLifetime)
	_, err := f.pc.Verify("phone", invalid)
	check(t, err)
	changed = c
	changed.SessionID = "another-session"
	reject(t, f.phone, f.pc, changed, store.ErrReplay)
	changed.Nonce = crypto.Nonce()
	check(t, f.pc.db.RevokeDevice("phone"))
	reject(t, f.phone, f.pc, changed, store.ErrInactive)
}

func TestExactSDPFingerprintSetEverySection(t *testing.T) {
	f := setup(t)
	for _, modify := range []func(*Content){
		func(c *Content) { c.DTLSFingerprints = nil },
		func(c *Content) { c.DTLSFingerprints = c.DTLSFingerprints[:1] },
		func(c *Content) { c.DTLSFingerprints = append(c.DTLSFingerprints, f.answer) },
		func(c *Content) { c.DTLSFingerprints = append(c.DTLSFingerprints, f.extra) },
		func(c *Content) { c.DTLSFingerprints[0].Algorithm = "sha-1" },
		func(c *Content) { c.DTLSFingerprints[0].Value = strings.ToUpper(f.offer.Value) },
		func(c *Content) { c.SDP = sessionHeader + dataMedia },
		func(c *Content) { c.SDP += attr(f.answer) },
		func(c *Content) { c.SDP += strings.Replace(attr(f.answer), "sha-256", "sha-1", 1) },
		func(c *Content) { c.SDP += "a=fingerprint:sha-256 AA:BB\r\n" },
		func(c *Content) { c.SDP = strings.Replace(c.SDP, attr(f.extra), attr(f.answer), 1) },
		func(c *Content) {
			c.SDP = sessionHeader + dataMedia + attr(f.offer) + attr(f.extra) + audioMedia
		},
	} {
		c := f.offerContent()
		modify(&c)
		reject(t, f.phone, f.pc, c, ErrFingerprint)
	}
	bad := f.offerContent()
	bad.SDP += "a=candidate:1 1 udp 1234 192.0.2.4 12345 typ relay\r\n"
	reject(t, f.phone, f.pc, bad, ErrCandidate)
	send(t, f.phone, f.pc, f.offerContent())
}

func TestBindingsCandidateOrderingAndHandshakeDTLS(t *testing.T) {
	f := setup(t)
	o := send(t, f.phone, f.pc, f.offerContent())
	if err := f.pc.VerifyHandshakeDTLSFingerprint("session", Initiator, f.offerDER); !errors.Is(err, ErrSession) {
		t.Fatal(err)
	}
	answer := f.answerContent(t, o)
	for _, modify := range []func(*Content){
		func(c *Content) { c.OfferDigest = digest(t, o.Content) },
		func(c *Content) { c.OfferNonce = crypto.Nonce() },
		func(c *Content) { c.SessionID = "another" },
	} {
		bad := answer
		modify(&bad)
		reject(t, f.pc, f.phone, bad, ErrSession)
	}
	early := f.candidateContent(t, o, signed(t, f.pc, answer))
	reject(t, f.phone, f.pc, early, ErrSession)
	if _, err := f.phone.Sign(early); !errors.Is(err, ErrSession) {
		t.Fatal("early outbound candidate", err)
	}
	a := send(t, f.pc, f.phone, answer)
	for _, modify := range []func(*Content){
		func(c *Content) { c.OfferDigest = digest(t, o.Content) },
		func(c *Content) { c.AnswerDigest = digest(t, a.Content) },
		func(c *Content) { c.OfferNonce = crypto.Nonce() },
		func(c *Content) { c.AnswerNonce = crypto.Nonce() },
		func(c *Content) { c.SessionID = "another" },
	} {
		bad := early
		modify(&bad)
		reject(t, f.phone, f.pc, bad, ErrSession)
	}
	bad := early
	bad.DTLSFingerprints = []Fingerprint{f.answer}
	reject(t, f.phone, f.pc, bad, ErrFingerprint)
	bad = early
	bad.SenderRole, bad.RecipientRole = Responder, Initiator
	reject(t, f.phone, f.pc, bad, ErrDirection)
	bad = early
	bad.Candidate = strings.Replace(bad.Candidate, "host", "relay", 1)
	reject(t, f.phone, f.pc, bad, ErrCandidate)
	bad = early
	bad.SDPMLineIndex = nil
	reject(t, f.phone, f.pc, bad, crypto.ErrWire)
	sig := signed(t, f.phone, early)
	tampered := bytes.Replace(wire(t, sig), []byte(`"sdpMLineIndex":0`), []byte(`"sdpMLineIndex":1`), 1)
	if _, err := f.pc.Verify("phone", tampered); !errors.Is(err, ErrSignature) {
		t.Fatal("index not covered", err)
	}
	send(t, f.phone, f.pc, early)
	responder := f.candidateContent(t, o, a)
	reverse(&responder, f.answer)
	send(t, f.pc, f.phone, responder)
	check(t, f.pc.VerifyHandshakeDTLSFingerprint("session", Initiator, f.offerDER))
	if err := f.pc.VerifyHandshakeDTLSFingerprint("session", Initiator, f.extraDER); !errors.Is(err, ErrFingerprint) {
		t.Fatal("accepted an overridden session pin", err)
	}
	check(t, f.phone.VerifyHandshakeDTLSFingerprint("session", Responder, f.answerDER))
	if err := f.pc.VerifyHandshakeDTLSFingerprint("session", Initiator, f.answerDER); !errors.Is(err, ErrFingerprint) {
		t.Fatal(err)
	}
	if err := f.pc.VerifyHandshakeDTLSFingerprint("session", Responder, f.answerDER); !errors.Is(err, ErrDirection) {
		t.Fatal(err)
	}
	check(t, f.pc.db.RevokeDevice("phone"))
	if err := f.pc.VerifyHandshakeDTLSFingerprint("session", Initiator, f.offerDER); !errors.Is(err, store.ErrInactive) {
		t.Fatal(err)
	}
	f.now = f.now.Add(time.Minute)
	if err := f.phone.VerifyHandshakeDTLSFingerprint("session", Responder, f.answerDER); !errors.Is(err, ErrSession) {
		t.Fatal(err)
	}
}

func TestConcurrentSignalReplay(t *testing.T) {
	f := setup(t)
	b := wire(t, signed(t, f.phone, f.offerContent()))
	var wins atomic.Int32
	var wg sync.WaitGroup
	for range 12 {
		wg.Go(func() {
			if _, err := f.pc.Verify("phone", b); err == nil {
				wins.Add(1)
			} else if !errors.Is(err, store.ErrReplay) {
				t.Error(err)
			}
		})
	}
	wg.Wait()
	if wins.Load() != 1 {
		t.Fatal("concurrent replay")
	}
}

func (f *fixture) editPC(t *testing.T, stmt string, args ...any) {
	t.Helper()
	db, err := sql.Open("sqlite", filepath.Join(f.dir, "pc.db"))
	check(t, err)
	defer db.Close()
	result, err := db.Exec(stmt, args...)
	check(t, err)
	n, err := result.RowsAffected()
	check(t, err)
	if n != 1 {
		t.Fatalf("expected to modify one peer, got %d", n)
	}
}

func TestSignalRejectsTamperedBinding(t *testing.T) {
	for _, change := range []string{"replace SPKI and hash", "corrupt seal", "machine scope", "missing approval", "invalid approval"} {
		t.Run(change, func(t *testing.T) {
			f := setup(t)
			o := send(t, f.phone, f.pc, f.offerContent())
			send(t, f.pc, f.phone, f.answerContent(t, o))
			signer := f.phone
			switch change {
			case "replace SPKI and hash":
				signer = f.open(t, "replacement")
				key := signer.db.Identity()
				f.editPC(t, "UPDATE devices SET public_spki=?,fingerprint=?", key.SPKI(), key.Fingerprint())
			case "corrupt seal":
				f.editPC(t, "UPDATE devices SET sealed_secret=zeroblob(80)")
			case "machine scope":
				purpose := "pair/pc/" + f.pc.db.Identity().Fingerprint() + "/phone/" + f.phone.db.Identity().Fingerprint()
				f.editPC(t, "UPDATE devices SET sealed_secret=?", storetest.MachineSeal(t, purpose))
			case "missing approval":
				f.editPC(t, "UPDATE devices SET approval=''")
			case "invalid approval":
				f.editPC(t, "UPDATE devices SET approval=?", f.phone.db.Identity().Sign(nil))
			}
			c := f.offerContent()
			c.SessionID = "new"
			if _, err := f.pc.Verify("phone", wire(t, signed(t, signer, c))); !errors.Is(err, crypto.ErrProtection) {
				t.Errorf("received signed offer: %v", err)
			}
			if seen, err := f.pc.db.Seen("phone", c.Nonce, f.now); err != nil || seen {
				t.Errorf("invalid approval consumed a nonce: %v", err)
			}
			if err := f.pc.VerifyHandshakeDTLSFingerprint("session", Initiator, f.offerDER); !errors.Is(err, crypto.ErrProtection) {
				t.Errorf("DTLS: %v", err)
			}
			c.SenderDeviceID, c.RecipientDeviceID = "pc", "phone"
			c.SessionID = "outbound"
			if _, err := f.pc.Sign(c); !errors.Is(err, crypto.ErrProtection) {
				t.Errorf("outbound offer: %v", err)
			}
		})
	}
}
