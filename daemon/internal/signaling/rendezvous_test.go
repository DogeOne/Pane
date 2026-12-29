package signaling

import (
	"bytes"
	"crypto/ed25519"
	"crypto/x509"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"pane/daemon/internal/crypto"
	"pane/daemon/internal/store"
	"pane/daemon/internal/stun"
)

func TestBoxVector(t *testing.T) {
	// Both the Ed25519 seed and IKM are 00 01 ... 1f. Test values only.
	ikm := make([]byte, 32)
	for i := range ikm {
		ikm[i] = byte(i)
	}
	ch, err := DeriveChannel(ikm, "pc", "phone", EpochSeconds, 6000000)
	check(t, err)
	nonce := [12]byte{0, 1, 2, 3, 4, 5, 6, 7, 8, 9, 10, 11}
	c := Rendezvous{Kind: Query, HostID: "pc", DeviceID: "phone", Nonce: crypto.Encode(ikm), IssuedAtUTC: "2027-01-15T08:00:00Z", ExpiresAtUTC: "2027-01-15T08:01:00Z"}
	key := ed25519.NewKeyFromSeed(ikm)
	spki, err := x509.MarshalPKIXPublicKey(key.Public())
	check(t, err)
	data, err := crypto.Canonical(c)
	check(t, err)
	sig := crypto.Encode(ed25519.Sign(key, data))
	checkSig := crypto.Verify(spki, data, sig)
	plain, err := crypto.Canonical(SignedRendezvous{"signed_rendezvous", c, sig})
	check(t, err)
	b, err := sealBox(ikm, ch.ChannelID, plain, nonce)
	check(t, err)
	out, err := OpenBox(ikm, ch.ChannelID, b)
	check(t, err)
	raw, err := crypto.Canonical(b)
	check(t, err)
	t.Logf("channel=%s spki=%s\n%s\n%s", ch.ChannelID, crypto.Encode(spki), plain, raw)
	if !checkSig || !bytes.Equal(plain, out) || crypto.SHA256(raw) != "01acd2275ade92716030c36ba5cd7b8d3bfe74464838829359cf1ec36640a567" {
		t.Fatal(crypto.SHA256(raw))
	}
}

func TestBoxAuthentication(t *testing.T) {
	f := setup(t)
	ch, err := DeriveChannel(f.key, "pc", "phone", EpochSeconds, 123)
	check(t, err)
	data := []byte(`{"message":"中文"}`)
	b, err := SealBox(f.key, ch.ChannelID, data)
	check(t, err)
	second, err := SealBox(f.key, ch.ChannelID, data)
	check(t, err)
	if second.Nonce == b.Nonce {
		t.Fatal("nonce reuse")
	}
	for _, bad := range []Box{{Version: 2, Nonce: b.Nonce, Ciphertext: b.Ciphertext}, {Version: 1, Nonce: b.Nonce + "=", Ciphertext: b.Ciphertext}, {Version: 1, Nonce: second.Nonce, Ciphertext: b.Ciphertext}, {Version: 1, Nonce: b.Nonce, Ciphertext: b.Ciphertext[:10]}, {Version: 1, Nonce: b.Nonce, Ciphertext: second.Ciphertext}} {
		if _, err = OpenBox(f.key, ch.ChannelID, bad); err == nil {
			t.Fatal(bad)
		}
	}
	if _, err = OpenBox(f.key, crypto.Nonce(), b); err == nil {
		t.Fatal("wrong channel")
	}
	if _, err = OpenBox(make([]byte, 32), ch.ChannelID, b); err == nil {
		t.Fatal("wrong key")
	}
	if _, err = SealBox(f.key[:31], ch.ChannelID, data); err == nil {
		t.Fatal("short key")
	}
	if _, err = SealBox(f.key, ch.ChannelID, []byte("junk")); err == nil {
		t.Fatal("invalid JSON")
	}
}

func TestMailboxRejectsRedirect(t *testing.T) {
	f := setup(t)
	dest := httptest.NewServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) { t.Error("relay redirect exposed a channel") }))
	defer dest.Close()
	origin := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Redirect(w, r, dest.URL+r.URL.Path, http.StatusTemporaryRedirect)
	}))
	defer origin.Close()
	m, err := NewMailbox(f.pc.db, "phone", origin.URL)
	check(t, err)
	defer m.Close()
	channel, err := m.Channel("pc", time.Now())
	check(t, err)
	if _, _, err = m.Poll(t.Context(), channel, 0, 0); err == nil {
		t.Fatal("GET redirect accepted")
	}
	if err = m.Post(t.Context(), channel, map[string]string{"test": "secret"}); err == nil {
		t.Fatal("POST redirect accepted")
	}
}

func TestSignedRendezvous(t *testing.T) {
	f := setup(t)
	for _, kind := range []string{Announce, Query} {
		sender, recipient := f.pc.db, f.phone.db
		c := Rendezvous{Kind: kind, HostID: "pc", DeviceID: "phone"}
		if kind == Query {
			sender, recipient = recipient, sender
		} else {
			c.NATType = stun.Cone
			c.Endpoints = []Endpoint{{"[2408::1]:44771", "ipv6_direct"}, {"203.0.113.1:44771", "ipv4_direct"}}
		}
		signed, err := SignRendezvous(sender, c)
		check(t, err)
		raw, err := crypto.Canonical(signed)
		check(t, err)
		if _, err = VerifyRendezvous(sender, recipient.LocalID(), raw); err == nil {
			t.Fatal("wrong direction")
		}
		for _, malformed := range []string{
			strings.Replace(string(raw), "nonce", "nonceX", 1), strings.Replace(string(raw), `"nonce":`, `"nonce":"x","nonce":`, 1),
			strings.Replace(string(raw), signed.Signature, crypto.Nonce(), 1), strings.Replace(string(raw), signed.Content.Nonce, crypto.Nonce(), 1),
		} {
			if _, err = VerifyRendezvous(recipient, sender.LocalID(), []byte(malformed)); err == nil {
				t.Fatal(malformed)
			}
		}
		got, err := VerifyRendezvous(recipient, sender.LocalID(), raw)
		check(t, err)
		if got.Kind != kind || got.Nonce != signed.Content.Nonce {
			t.Fatal(got)
		}
		if _, err = VerifyRendezvous(recipient, sender.LocalID(), raw); !errors.Is(err, store.ErrReplay) {
			t.Fatal("replay", err)
		}
	}
}

func TestRendezvousRejectsSignedInvalidContent(t *testing.T) {
	f := setup(t)
	valid, err := SignRendezvous(f.pc.db, Rendezvous{Kind: Announce, HostID: "pc", DeviceID: "phone", NATType: stun.Unknown})
	check(t, err)
	now := time.Now().UTC()
	for _, change := range []func(*Rendezvous){
		func(c *Rendezvous) { c.HostIdentityKey = crypto.Encode(f.phone.db.Identity().SPKI()) },
		func(c *Rendezvous) { c.DeviceID = "other" },
		func(c *Rendezvous) { c.Nonce = crypto.Encode(make([]byte, 31)) },
		func(c *Rendezvous) { c.ExpiresAtUTC = now.Add(121 * time.Second).Format(time.RFC3339Nano) },
		func(c *Rendezvous) { c.IssuedAtUTC = now.Add(35 * time.Second).Format(time.RFC3339Nano) },
		func(c *Rendezvous) {
			c.IssuedAtUTC = now.Add(-time.Minute).Format(time.RFC3339Nano)
			c.ExpiresAtUTC = now.Add(-31 * time.Second).Format(time.RFC3339Nano)
		},
		func(c *Rendezvous) { c.Endpoints = []Endpoint{{"turn:bad:1", "relay"}} },
		func(c *Rendezvous) { c.Endpoints = []Endpoint{{"100.64.1.9:44771", "ipv4_direct"}} },
		func(c *Rendezvous) { c.Endpoints = []Endpoint{{"home.local:44771", "ipv4_direct"}} },
		func(c *Rendezvous) { c.NATType = "turn" },
		func(c *Rendezvous) { c.Endpoints = nil },
	} {
		bad := valid
		change(&bad.Content)
		data, err := crypto.Canonical(bad.Content)
		check(t, err)
		bad.Signature = f.pc.db.Identity().Sign(data)
		raw, err := crypto.Canonical(bad)
		check(t, err)
		if _, err = VerifyRendezvous(f.phone.db, "pc", raw); err == nil {
			t.Fatal("accepted invalid signed content", string(raw))
		}
	}
	raw, err := crypto.Canonical(valid)
	check(t, err)
	_, err = VerifyRendezvous(f.phone.db, "pc", raw)
	check(t, err)
	check(t, f.phone.db.Close())
	reopened := f.open(t, "phone")
	if _, err = VerifyRendezvous(reopened.db, "pc", raw); !errors.Is(err, store.ErrReplay) {
		t.Fatal(err)
	}
}
