// Package pairing implements the short-lived, QR-pinned LAN pairing exchange.
// The two nonces are fresh X25519 public keys. Both role signatures therefore
// cover the key exchange without adding fields to the v1 schema.
package pairing

import (
	"crypto/sha256"
	"encoding/binary"
	"encoding/hex"
	"errors"
	"fmt"
	"time"

	"pane/daemon/internal/crypto"
)

const lifetime = 2 * time.Minute
const MaxLifetime = 5 * time.Minute

var (
	ErrInvite    = errors.New("unknown, expired or consumed invite")
	ErrChallenge = errors.New("invalid or expired pairing challenge")
	ErrSignature = errors.New("invalid pairing proof")
	ErrApproval  = errors.New("pairing not confirmed")
	ErrLimited   = errors.New("too many pairing attempts")
)

type Invite struct {
	Kind               string   `json:"kind"`
	HostKeyFingerprint string   `json:"hostKeyFingerprint"`
	InviteToken        string   `json:"inviteToken"`
	ExpiresAt          string   `json:"expiresAt"`
	LANHints           []string `json:"lanHints,omitempty"`
	SingleUse          bool     `json:"singleUse"`
}

type Challenge struct {
	Kind             string `json:"kind"`
	HostDeviceID     string `json:"hostDeviceId"`
	PhoneDeviceID    string `json:"phoneDeviceId"`
	HostIdentityKey  string `json:"hostIdentityKey"`
	PhoneIdentityKey string `json:"phoneIdentityKey"`
	InviteDigest     string `json:"inviteDigest"`
	HostNonce        string `json:"hostNonce"`
	PhoneNonce       string `json:"phoneNonce"`
	ExpiresAt        string `json:"expiresAt"`
}

type Response struct {
	Kind           string    `json:"kind"`
	Challenge      Challenge `json:"challenge"`
	HostSignature  string    `json:"hostSignature"`
	PhoneSignature string    `json:"phoneSignature"`
}

type Confirmation struct {
	Kind             string `json:"kind"`
	TranscriptDigest string `json:"transcriptDigest"`
	SAS              string `json:"sas"`
	SASMatched       bool   `json:"sasMatched"`
	HostConfirmed    bool   `json:"hostConfirmed"`
}

// Comparison is a local display value, never an authorization from the wire.
type Comparison struct {
	PhoneDeviceID    string `json:"phoneDeviceId"`
	TranscriptDigest string `json:"transcriptDigest"`
	SAS              string `json:"sas"`
	InviteDigest     string `json:"inviteDigest"`
}

func (v Comparison) confirmed() Confirmation {
	return Confirmation{"sas_confirmation", v.TranscriptDigest, v.SAS, true, true}
}

func (i Invite) valid(now time.Time) bool {
	expiry, err := crypto.ParseUTC(i.ExpiresAt)
	if err != nil || !expiry.After(now) || expiry.After(now.Add(MaxLifetime+30*time.Second)) ||
		i.Kind != "invite" || !i.SingleUse || !crypto.ValidDigest(i.HostKeyFingerprint) || !crypto.ValidNonce(i.InviteToken) {
		return false
	}
	for _, hint := range i.LANHints {
		if hint == "" {
			return false
		}
	}
	return true
}

func roleProof(role string, canonical []byte) []byte {
	return append([]byte("pane/v1/pairing/"+role+"\x00"), canonical...)
}

func verify(r Response) (Comparison, error) {
	c := r.Challenge
	host, err := crypto.Decode(c.HostIdentityKey)
	if err != nil {
		return Comparison{}, ErrChallenge
	}
	phone, err := crypto.Decode(c.PhoneIdentityKey)
	if err != nil {
		return Comparison{}, ErrChallenge
	}
	data, err := crypto.Canonical(c)
	if err != nil || r.Kind != "response" || !crypto.Verify(host, roleProof("host", data), r.HostSignature) ||
		!crypto.Verify(phone, roleProof("phone", data), r.PhoneSignature) {
		return Comparison{}, ErrSignature
	}
	canonical, err := crypto.Canonical(r)
	if err != nil {
		return Comparison{}, err
	}
	digest := sha256.Sum256(canonical)
	sas := fmt.Sprintf("%06d", binary.BigEndian.Uint32(digest[:4])%1000000)
	return Comparison{c.PhoneDeviceID, hex.EncodeToString(digest[:]), sas, c.InviteDigest}, nil
}
