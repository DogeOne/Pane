package crypto

import (
	"crypto/ecdh"
	"encoding/hex"
	"encoding/json"
	"os"
	"testing"
)

// Keep deterministic key injection inside this package's tests. Production
// exchanges always generate fresh keys, even for the reference phone.
func TestSharedVectorsPairingSecret(t *testing.T) {
	data, err := os.ReadFile("../../../shared/vectors/v1-interop.json")
	if err != nil {
		t.Fatal(err)
	}
	type key struct{ X25519Private string }
	var vectors struct {
		Pairing struct {
			Host, Phone key
			Response    struct {
				Challenge struct{ HostNonce, PhoneNonce string }
			}
			ResponseSHA256, SecretHex string
		}
	}
	if err := json.Unmarshal(data, &vectors); err != nil {
		t.Fatal(err)
	}
	v := vectors.Pairing
	c := v.Response.Challenge
	check := func(k key, nonce, peer string) {
		t.Helper()
		raw, err := Decode(k.X25519Private)
		if err != nil {
			t.Fatal(err)
		}
		private, err := ecdh.X25519().NewPrivateKey(raw)
		if err != nil {
			t.Fatal(err)
		}
		exchange := PairingExchange{private}
		if exchange.Nonce() != nonce {
			t.Fatal("wrong X25519 public nonce")
		}
		secret, err := exchange.Secret(peer, v.ResponseSHA256)
		if err != nil || len(secret) != 32 || hex.EncodeToString(secret) != v.SecretHex {
			t.Fatalf("pairing key = %x, err = %v", secret, err)
		}
	}
	check(v.Host, c.HostNonce, c.PhoneNonce)
	check(v.Phone, c.PhoneNonce, c.HostNonce)
}
