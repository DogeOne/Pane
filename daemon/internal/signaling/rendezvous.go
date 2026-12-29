package signaling

import (
	"crypto/aes"
	"crypto/cipher"
	"crypto/hkdf"
	"crypto/rand"
	"crypto/sha256"
	"encoding/json/jsontext"
	"time"

	"pane/daemon/internal/crypto"
	"pane/daemon/internal/netguard"
	"pane/daemon/internal/signalrelay"
	"pane/daemon/internal/store"
	"pane/daemon/internal/stun"
)

const (
	EpochSeconds   = 300
	boxInfo        = "pane/v1/signal-box"
	rendezvousSkew = 30 * time.Second
	Announce       = "endpoint_announce"
	Query          = "endpoint_query"
)

type Box = signalrelay.Box

func boxCipher(key []byte, channelID string) (cipher.AEAD, error) {
	if len(key) != 32 || !signalrelay.ValidChannel(channelID) {
		return nil, ErrChannel
	}
	k, err := hkdf.Key(sha256.New, key, []byte(channelID), boxInfo, 32)
	if err != nil {
		return nil, err
	}
	defer clear(k)
	block, err := aes.NewCipher(k)
	if err != nil {
		return nil, err
	}
	return cipher.NewGCM(block)
}

func SealBox(key []byte, channelID string, plaintext []byte) (Box, error) {
	var nonce [12]byte
	rand.Read(nonce[:])
	return sealBox(key, channelID, plaintext, nonce)
}

func sealBox(key []byte, channelID string, plaintext []byte, nonce [12]byte) (Box, error) {
	a, err := boxCipher(key, channelID)
	if err != nil {
		return Box{}, err
	}
	if !jsontext.Value(plaintext).IsValid() {
		return Box{}, crypto.ErrWire
	}
	ciphertext := a.Seal(nil, nonce[:], plaintext, []byte(boxInfo+"\x00"+channelID))
	return Box{Version: 1, Nonce: crypto.Encode(nonce[:]), Ciphertext: crypto.Encode(ciphertext)}, nil
}

func OpenBox(key []byte, channelID string, b Box) ([]byte, error) {
	a, err := boxCipher(key, channelID)
	if err != nil {
		return nil, err
	}
	if !b.Valid() {
		return nil, crypto.ErrWire
	}
	nonce, _ := crypto.Decode(b.Nonce)
	ciphertext, _ := crypto.Decode(b.Ciphertext)
	plaintext, err := a.Open(nil, nonce, ciphertext, []byte(boxInfo+"\x00"+channelID))
	if err != nil || !jsontext.Value(plaintext).IsValid() {
		return nil, crypto.ErrWire
	}
	return plaintext, nil
}

type Endpoint struct {
	Address string `json:"address"`
	Mode    string `json:"mode"`
}
type Rendezvous struct {
	Kind            string     `json:"kind"`
	HostID          string     `json:"hostId"`
	DeviceID        string     `json:"deviceId"`
	HostIdentityKey string     `json:"hostIdentityKey,omitempty"`
	Nonce           string     `json:"nonce"`
	IssuedAtUTC     string     `json:"issuedAtUtc"`
	ExpiresAtUTC    string     `json:"expiresAtUtc"`
	NATType         string     `json:"natType,omitempty"`
	Endpoints       []Endpoint `json:"endpoints,omitzero"`
}
type SignedRendezvous struct {
	Kind      string     `json:"kind"`
	Content   Rendezvous `json:"content"`
	Signature string     `json:"signature"`
}

func (c Rendezvous) validate(sender, recipient, pin string, now time.Time) (time.Time, error) {
	var zero time.Time
	issued, e := crypto.ParseUTC(c.IssuedAtUTC)
	expiry, err := crypto.ParseUTC(c.ExpiresAtUTC)
	if e != nil || err != nil || !expiry.After(issued) || expiry.Sub(issued) > maxLifetime || issued.After(now.Add(rendezvousSkew)) || !expiry.Add(rendezvousSkew).After(now) {
		return zero, ErrLifetime
	}
	nonce, err := crypto.Decode(c.Nonce)
	if err != nil || len(nonce) != 32 || !crypto.ValidID(c.HostID) || !crypto.ValidID(c.DeviceID) || c.HostID == c.DeviceID {
		return zero, crypto.ErrWire
	}
	switch c.Kind {
	case Query:
		if c.HostID != recipient || c.DeviceID != sender {
			return zero, ErrDirection
		}
		if c.HostIdentityKey != "" || c.NATType != "" || c.Endpoints != nil {
			return zero, crypto.ErrWire
		}
	case Announce:
		if c.HostID != sender || c.DeviceID != recipient {
			return zero, ErrDirection
		}
		spki, err := crypto.Decode(c.HostIdentityKey)
		if err != nil || crypto.SHA256(spki) != pin {
			return zero, ErrSignature
		}
		switch c.NATType {
		case stun.Unknown, stun.Cone, stun.Symmetric, stun.IPv6Direct:
		default:
			return zero, crypto.ErrWire
		}
		if c.Endpoints == nil {
			return zero, crypto.ErrWire
		}
		for _, ep := range c.Endpoints {
			if ep.Address == "" || !store.ValidWANEndpoint(ep.Address) || ep.Mode != netguard.IPv4 && ep.Mode != netguard.IPv6 && ep.Mode != netguard.Overlay {
				return zero, crypto.ErrWire
			}
		}
	default:
		return zero, crypto.ErrWire
	}
	return expiry, nil
}

// SignRendezvous fills fresh nonce, lifetime and local host key when omitted.
func SignRendezvous(db *store.Store, c Rendezvous) (SignedRendezvous, error) {
	now := time.Now().UTC()
	peer := c.HostID
	if c.Kind == Announce {
		peer = c.DeviceID
		if c.HostIdentityKey == "" {
			c.HostIdentityKey = crypto.Encode(db.Identity().SPKI())
		}
		if c.Endpoints == nil {
			c.Endpoints = []Endpoint{}
		}
	}
	if c.Nonce == "" {
		c.Nonce = crypto.Nonce()
	}
	if c.IssuedAtUTC == "" {
		c.IssuedAtUTC = now.Format(time.RFC3339Nano)
	}
	if c.ExpiresAtUTC == "" {
		c.ExpiresAtUTC = now.Add(90 * time.Second).Format(time.RFC3339Nano)
	}
	if _, err := c.validate(db.LocalID(), peer, db.Identity().Fingerprint(), now); err != nil {
		return SignedRendezvous{}, err
	}
	if _, err := db.Peer(peer); err != nil {
		return SignedRendezvous{}, err
	}
	data, err := crypto.Canonical(c)
	if err != nil {
		return SignedRendezvous{}, err
	}
	return SignedRendezvous{"signed_rendezvous", c, db.Identity().Sign(data)}, nil
}

// VerifyRendezvous binds the sender to a local pairing, independently of the
// relay and the self-description. RecordNonce performs the atomic replay check.
func VerifyRendezvous(db *store.Store, expectedSender string, wire []byte) (Rendezvous, error) {
	msg, err := crypto.DecodeWire[SignedRendezvous](wire)
	if err != nil || msg.Kind != "signed_rendezvous" {
		return Rendezvous{}, crypto.ErrWire
	}
	peer, err := db.Peer(expectedSender)
	if err != nil {
		return Rendezvous{}, err
	}
	c := msg.Content
	data, err := crypto.Canonical(c)
	if err != nil || !crypto.Verify(peer.SPKI, data, msg.Signature) {
		return Rendezvous{}, ErrSignature
	}
	now := time.Now()
	expiry, err := c.validate(expectedSender, db.LocalID(), peer.Fingerprint, now)
	if err != nil {
		return Rendezvous{}, err
	}
	seen, err := db.Seen(expectedSender, c.Nonce, now)
	if err != nil {
		return Rendezvous{}, err
	}
	if seen {
		return Rendezvous{}, store.ErrReplay
	}
	if err = db.RecordNonce(expectedSender, expectedSender, c.Nonce, now, expiry.Add(rendezvousSkew)); err != nil {
		return Rendezvous{}, err
	}
	return c, nil
}
