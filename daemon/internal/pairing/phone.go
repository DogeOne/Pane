package pairing

import (
	"time"

	"connect/daemon/internal/crypto"
)

// Phone is a single-use reference peer for v1 and offline interoperability tests.
// Use the scanned invite's host pin for TLS before transmitting the token.
type Phone struct {
	id        string
	identity  *crypto.Identity
	invite    Invite
	private   *crypto.PairingExchange
	nonce     string
	display   Comparison
	hostNonce string
}

func NewPhone(id string, key *crypto.Identity, i Invite, now time.Time) (*Phone, error) {
	if !i.valid(now) || !crypto.ValidID(id) || key == nil || key.Fingerprint() == i.HostKeyFingerprint {
		return nil, ErrInvite
	}
	private, err := crypto.NewPairingExchange()
	if err != nil {
		return nil, err
	}
	i.LANHints = append([]string(nil), i.LANHints...)
	return &Phone{id: id, identity: key, invite: i, private: private, nonce: private.Nonce()}, nil
}

func (p *Phone) Nonce() string { return p.nonce }

func (p *Phone) Respond(c Challenge, hostProof string, now time.Time) (Response, Comparison, error) {
	digest, err := crypto.Digest(p.invite)
	if err != nil || !p.invite.valid(now) || p.private == nil || p.display != (Comparison{}) || c.Kind != "challenge" ||
		c.InviteDigest != digest || c.ExpiresAt != p.invite.ExpiresAt || !crypto.ValidID(c.HostDeviceID) ||
		c.HostDeviceID == p.id || c.PhoneDeviceID != p.id || c.PhoneNonce != p.nonce || c.PhoneIdentityKey != crypto.Encode(p.identity.SPKI()) {
		return Response{}, Comparison{}, ErrChallenge
	}
	nonce, err := crypto.Decode(c.HostNonce)
	if err != nil || len(nonce) != 32 || c.HostNonce == p.nonce {
		return Response{}, Comparison{}, ErrChallenge
	}
	host, err := crypto.Decode(c.HostIdentityKey)
	if err != nil || crypto.SHA256(host) != p.invite.HostKeyFingerprint {
		return Response{}, Comparison{}, ErrChallenge
	}
	canonical, err := crypto.Canonical(c)
	if err != nil || !crypto.Verify(host, roleProof("host", canonical), hostProof) {
		return Response{}, Comparison{}, ErrSignature
	}
	r := Response{"response", c, hostProof, p.identity.Sign(roleProof("phone", canonical))}
	display, err := verify(r)
	if err != nil {
		return Response{}, Comparison{}, err
	}
	p.display, p.hostNonce = display, c.HostNonce
	return r, display, nil
}

// Finish releases the phone's copy only after receiving the matching
// confirmation on the pinned connection. The caller must protect it at rest.
func (p *Phone) Finish(c Confirmation, now time.Time) ([]byte, error) {
	if p.private == nil || p.display == (Comparison{}) || c != p.display.confirmed() || !p.invite.valid(now) {
		return nil, ErrApproval
	}
	private := p.private
	p.private = nil
	return private.Secret(p.hostNonce, p.display.TranscriptDigest)
}
