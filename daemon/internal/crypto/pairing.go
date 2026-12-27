package crypto

import (
	"crypto/ecdh"
	"crypto/hkdf"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"errors"
)

var ErrExchange = errors.New("invalid pairing key exchange")

// PairingExchange belongs to a single invitation. Its fresh X25519 public
// value doubles as the signed challenge nonce. Neither long-term identity
// private key nor any DTLS key is an input to key agreement.
type PairingExchange struct{ private *ecdh.PrivateKey }

func NewPairingExchange() (*PairingExchange, error) {
	private, err := ecdh.X25519().GenerateKey(rand.Reader)
	if err != nil {
		return nil, err
	}
	return &PairingExchange{private}, nil
}

func (e *PairingExchange) Nonce() string { return Encode(e.private.PublicKey().Bytes()) }

// Secret binds 32 bytes of pair-specific key material to the verified response.
func (e *PairingExchange) Secret(peerNonce, transcriptDigest string) ([]byte, error) {
	raw, err := Decode(peerNonce)
	if err != nil || peerNonce == e.Nonce() || !ValidDigest(transcriptDigest) {
		return nil, ErrExchange
	}
	peer, err := ecdh.X25519().NewPublicKey(raw)
	if err != nil {
		return nil, ErrExchange
	}
	shared, err := e.private.ECDH(peer)
	if err != nil {
		return nil, ErrExchange
	}
	defer clear(shared)
	salt, err := hex.DecodeString(transcriptDigest)
	if err != nil {
		return nil, ErrExchange
	}
	return hkdf.Key(sha256.New, shared, salt, "connect/v1/per_device_pairing_key", 32)
}
