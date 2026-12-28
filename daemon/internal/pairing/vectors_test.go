package pairing

import (
	"crypto/ed25519"
	"crypto/x509"
	"encoding/json"
	"os"
	"testing"
	"time"

	"pane/daemon/internal/crypto"
)

func TestSharedVectorsPairingProof(t *testing.T) {
	data, err := os.ReadFile("../../../shared/vectors/v1-interop.json")
	if err != nil {
		t.Fatal(err)
	}
	type identity struct{ Ed25519Seed string }
	var vectors struct {
		Pairing struct {
			Host, Phone         identity
			Invite, Response    json.RawMessage
			ResponseSHA256, SAS string
		}
	}
	if err := json.Unmarshal(data, &vectors); err != nil {
		t.Fatal(err)
	}
	v := vectors.Pairing
	invite, err := crypto.DecodeWire[Invite](v.Invite)
	if err != nil {
		t.Fatal(err)
	}
	response, err := crypto.DecodeWire[Response](v.Response)
	if err != nil {
		t.Fatal(err)
	}
	c := response.Challenge
	digest, err := crypto.Digest(invite)
	if err != nil || !invite.valid(time.Date(2030, 1, 1, 0, 0, 0, 0, time.UTC)) ||
		c.Kind != "challenge" || c.ExpiresAt != invite.ExpiresAt || c.InviteDigest != digest {
		t.Fatalf("invite binding = %s, err = %v", digest, err)
	}
	canonical, err := crypto.Canonical(c)
	if err != nil {
		t.Fatal(err)
	}
	check := func(role string, id identity, public, signature string) {
		t.Helper()
		seed, err := crypto.Decode(id.Ed25519Seed)
		if err != nil || len(seed) != ed25519.SeedSize {
			t.Fatal("invalid test seed")
		}
		key := ed25519.NewKeyFromSeed(seed)
		der, err := x509.MarshalPKIXPublicKey(key.Public())
		if err != nil || crypto.Encode(der) != public || (role == "host" && crypto.SHA256(der) != invite.HostKeyFingerprint) {
			t.Fatalf("%s SPKI mismatch", role)
		}
		if crypto.Encode(ed25519.Sign(key, roleProof(role, canonical))) != signature {
			t.Fatalf("%s signature mismatch", role)
		}
	}
	check("host", v.Host, c.HostIdentityKey, response.HostSignature)
	check("phone", v.Phone, c.PhoneIdentityKey, response.PhoneSignature)
	got, err := verify(response)
	if err != nil || got.TranscriptDigest != v.ResponseSHA256 || got.SAS != v.SAS || len(got.SAS) != 6 {
		t.Fatalf("comparison = %+v, err = %v", got, err)
	}
}
