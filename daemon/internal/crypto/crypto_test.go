package crypto

import (
	"bytes"
	"crypto/ecdsa"
	"crypto/ed25519"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/x509"
	"strings"
	"testing"
	"time"
)

func TestLeafRenewalKeepsIdentity(t *testing.T) {
	key, err := NewIdentity()
	if err != nil {
		t.Fatal(err)
	}
	get, err := key.CertificateSource()
	if err != nil {
		t.Fatal(err)
	}
	first, err := get()
	if err != nil {
		t.Fatal(err)
	}
	// Simulate the start of the renewal window before any TLS users exist.
	first.Leaf.NotAfter = time.Now().Add(time.Minute)
	next, err := get()
	if err != nil {
		t.Fatal(err)
	}
	if bytes.Equal(first.Leaf.Raw, next.Leaf.Raw) || SHA256(next.Leaf.RawSubjectPublicKeyInfo) != key.Fingerprint() {
		t.Fatal("expected renewed certificate under the same pin")
	}
}

func TestFreshPairingExchangeBindsVerifiedTranscript(t *testing.T) {
	a, err := NewPairingExchange()
	if err != nil {
		t.Fatal(err)
	}
	b, err := NewPairingExchange()
	if err != nil {
		t.Fatal(err)
	}
	digest := SHA256([]byte("verified response"))
	secret, err := a.Secret(b.Nonce(), digest)
	if err != nil || len(secret) != 32 {
		t.Fatal("invalid secret", err)
	}
	other, err := b.Secret(a.Nonce(), digest)
	if err != nil || !bytes.Equal(secret, other) {
		t.Fatal("key agreement failed", err)
	}
	changed, err := a.Secret(b.Nonce(), SHA256([]byte("other response")))
	if err != nil || bytes.Equal(secret, changed) {
		t.Fatal("missing transcript binding", err)
	}
	for _, invalid := range []string{a.Nonce(), Encode(make([]byte, 32)), "invalid"} {
		if _, err := a.Secret(invalid, digest); err == nil {
			t.Fatal("invalid exchange accepted")
		}
	}
}

func TestDPAPICurrentUserPurposeAndTamper(t *testing.T) {
	secret := make([]byte, 32)
	rand.Read(secret)
	blob, err := Seal("peer/a", secret)
	if err != nil {
		t.Fatal(err)
	}
	opened, err := Unseal("peer/a", blob)
	if err != nil || !bytes.Equal(opened, secret) || bytes.Contains(blob, secret) {
		t.Fatal("DPAPI round trip failed", err)
	}
	reject := func(purpose string, b []byte) {
		t.Helper()
		if got, err := Unseal(purpose, b); err == nil || got != nil {
			t.Fatal("returned plaintext on invalid input")
		}
	}
	reject("peer/b", blob)
	reject("", blob)
	reject("peer/a", nil)
	reject("peer/a", blob[:len(blob)-1])
	reject("peer/a", append(bytes.Clone(blob), 0))
	for _, offset := range []int{0, 8, len(blob) / 2, len(blob) - 33, len(blob) - 1} {
		altered := bytes.Clone(blob)
		altered[offset] ^= 1
		reject("peer/a", altered)
	}
}

func TestIdentityAndEphemeralCertificateSeparation(t *testing.T) {
	key, err := NewIdentity()
	if err != nil {
		t.Fatal(err)
	}
	sealed, err := key.SealPrivate("pc")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := OpenIdentity("other", key.SPKI(), sealed); err == nil {
		t.Fatal("unbound identity")
	}
	restored, err := OpenIdentity("pc", key.SPKI(), sealed)
	if err != nil {
		t.Fatal(err)
	}
	msg := []byte("proof")
	if !Verify(key.SPKI(), msg, restored.Sign(msg)) {
		t.Fatal("identity changed")
	}
	cert, err := restored.MTLSCertificate()
	if err != nil {
		t.Fatal(err)
	}
	if cert.Leaf.Subject.CommonName != "Pane identity" {
		t.Fatalf("unexpected mTLS certificate name %q", cert.Leaf.Subject.CommonName)
	}
	if _, ok := cert.Leaf.PublicKey.(ed25519.PublicKey); !ok || !ValidDigest(key.Fingerprint()) ||
		SHA256(cert.Leaf.RawSubjectPublicKeyInfo) != key.Fingerprint() {
		t.Fatal("bad mTLS pin")
	}
	var previous []byte
	for range 2 {
		dtls, fp, err := DTLSCertificate()
		if err != nil {
			t.Fatal(err)
		}
		if dtls.Leaf.Subject.CommonName != "Pane DTLS" {
			t.Fatalf("unexpected DTLS certificate name %q", dtls.Leaf.Subject.CommonName)
		}
		p, ok := dtls.Leaf.PublicKey.(*ecdsa.PublicKey)
		if !ok || p.Curve != elliptic.P256() || !ValidDigest(fp) || fp != SHA256(dtls.Certificate[0]) ||
			bytes.Equal(dtls.Leaf.RawSubjectPublicKeyInfo, previous) {
			t.Fatal("DTLS certificate reused or wrong type")
		}
		previous = dtls.Leaf.RawSubjectPublicKeyInfo
		for _, leaf := range []*x509.Certificate{dtls.Leaf, cert.Leaf} {
			if err := leaf.CheckSignature(leaf.SignatureAlgorithm, leaf.RawTBSCertificate, leaf.Signature); err != nil {
				t.Fatal(err)
			}
		}
	}
}

func TestRFC8785AndStrictWire(t *testing.T) {
	in := map[string]any{"\ufb33": 0, "😀": true, "<>&": []any{map[string]any{"b": 1e-7, "a": "\u2028"}}}
	got, err := Canonical(in)
	want := "{\"<>&\":[{\"a\":\"\u2028\",\"b\":1e-7}],\"😀\":true,\"\ufb33\":0}"
	if err != nil || string(got) != want {
		t.Fatalf("JCS %s %v", got, err)
	}
	type obj struct {
		ID string `json:"id"`
	}
	for _, data := range []string{`{}`, `{"id":null}`, `{"ID":"x"}`, `{"id":"a","id":"b"}`, `{"id":"a","z":0}`, `{"id":"\ud800"}`, "{\"id\":\"\xff\"}"} {
		if _, err := DecodeWire[obj]([]byte(data)); err == nil {
			t.Fatalf("accepted %q", data)
		}
	}
	if _, err := DecodeWire[obj]([]byte(`{ "id" : "a" }`)); err != nil {
		t.Fatal(err)
	}
	for _, v := range []string{strings.Repeat("a", 22), Nonce() + "=", Nonce() + "\n", ""} {
		if ValidNonce(v) {
			t.Fatal("invalid base64url accepted")
		}
	}
}
