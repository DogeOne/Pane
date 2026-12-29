package pairing

import (
	"sync"
	"time"

	"pane/daemon/internal/crypto"
	"pane/daemon/internal/store"
)

type issued struct {
	digest string
	expiry time.Time
}

type exchange struct {
	challenge  Challenge
	expiry     time.Time
	private    *crypto.PairingExchange
	comparison Comparison
}

type Host struct {
	db        *store.Store
	now       func() time.Time
	mu        sync.Mutex
	invites   map[string]issued
	pending   map[string]exchange
	missReset time.Time
	misses    int
}

func NewHost(db *store.Store) *Host {
	return &Host{db: db, now: time.Now, invites: make(map[string]issued), pending: make(map[string]exchange)}
}

func (h *Host) prune(now time.Time) {
	for token, i := range h.invites {
		if !i.expiry.After(now) {
			delete(h.invites, token)
		}
	}
	for nonce, p := range h.pending {
		if !p.expiry.After(now) {
			delete(h.pending, nonce)
		}
	}
}

func (h *Host) CreateInvite(hints ...string) (Invite, error) {
	return h.CreateInviteTTL(lifetime, hints...)
}

func (h *Host) CreateInviteTTL(ttl time.Duration, hints ...string) (Invite, error) {
	if ttl <= 0 || ttl > MaxLifetime {
		return Invite{}, ErrInvite
	}
	h.mu.Lock()
	defer h.mu.Unlock()
	now := h.now()
	h.prune(now)
	expiry := now.Add(ttl)
	i := Invite{"invite", h.db.Identity().Fingerprint(), crypto.Nonce(), expiry.UTC().Format(time.RFC3339Nano), hints, true}
	if !i.valid(now) {
		return Invite{}, ErrInvite
	}
	digest, err := crypto.Digest(i)
	if err != nil {
		return Invite{}, err
	}
	h.invites[i.InviteToken] = issued{digest, expiry}
	return i, nil
}

// Challenge consumes the token under the same lock as lookup. The phone key
// comes from the pairing TLS connection, never from a discovery record.
func (h *Host) Challenge(i Invite, phoneID, phoneNonce string, phoneSPKI []byte) (Challenge, string, error) {
	h.mu.Lock()
	defer h.mu.Unlock()
	now := h.now()
	// A known token has exactly one attempt of its own. Misses only pay
	// for a bounded lookup, never a scan of all pending exchanges or proofs.
	var invite issued
	if len(i.InviteToken) == 43 {
		invite = h.invites[i.InviteToken]
		delete(h.invites, i.InviteToken)
	}
	if !invite.expiry.After(now) {
		if !now.Before(h.missReset) {
			h.missReset = now.Add(time.Minute)
			h.misses = 0
		}
		if h.misses >= 32 {
			return Challenge{}, "", ErrLimited
		}
		h.misses++
		return Challenge{}, "", ErrInvite
	}
	h.prune(now)
	digest, err := crypto.Digest(i)
	if err != nil || digest != invite.digest || !i.valid(now) {
		return Challenge{}, "", ErrInvite
	}
	nonce, err := crypto.Decode(phoneNonce)
	if err != nil || len(nonce) != 32 || !crypto.ValidID(phoneID) || phoneID == h.db.LocalID() ||
		crypto.SHA256(phoneSPKI) == i.HostKeyFingerprint {
		return Challenge{}, "", ErrChallenge
	}
	if _, err := crypto.ParseIdentity(phoneSPKI); err != nil {
		return Challenge{}, "", ErrChallenge
	}
	private, err := crypto.NewPairingExchange()
	if err != nil {
		return Challenge{}, "", err
	}
	hostNonce := private.Nonce()
	c := Challenge{
		Kind: "challenge", HostDeviceID: h.db.LocalID(), PhoneDeviceID: phoneID,
		HostIdentityKey: crypto.Encode(h.db.Identity().SPKI()), PhoneIdentityKey: crypto.Encode(phoneSPKI),
		InviteDigest: digest, HostNonce: hostNonce, PhoneNonce: phoneNonce, ExpiresAt: i.ExpiresAt,
	}
	data, err := crypto.Canonical(c)
	if err != nil {
		return Challenge{}, "", err
	}
	h.pending[hostNonce] = exchange{challenge: c, expiry: invite.expiry, private: private}
	return c, h.db.Identity().Sign(roleProof("host", data)), nil
}

func (h *Host) VerifyResponse(r Response) (Comparison, error) {
	h.mu.Lock()
	defer h.mu.Unlock()
	h.prune(h.now())
	nonce := r.Challenge.HostNonce
	p, ok := h.pending[nonce]
	if !ok || p.challenge != r.Challenge || p.comparison != (Comparison{}) {
		return Comparison{}, ErrChallenge
	}
	display, err := verify(r)
	if err != nil {
		return Comparison{}, err
	}
	p.comparison = display
	h.pending[nonce] = p
	return display, nil
}

// Confirm is a local-only operation. A negative decision consumes the pending
// exchange. There is no API to import a peer's confirmation on the PC.
func (h *Host) Confirm(display Comparison, sasMatched, hostConfirmed bool) (Confirmation, error) {
	return h.confirm(display, sasMatched, hostConfirmed, false)
}

const recoveryWindow = 10 * time.Minute

func (h *Host) confirm(display Comparison, sasMatched, hostConfirmed, provisional bool) (Confirmation, error) {
	h.mu.Lock()
	defer h.mu.Unlock()
	now := h.now()
	h.prune(now)
	if display.TranscriptDigest == "" {
		return Confirmation{}, ErrApproval
	}
	for nonce, p := range h.pending {
		if p.comparison != display {
			continue
		}
		delete(h.pending, nonce)
		spki, err := crypto.Decode(p.challenge.PhoneIdentityKey)
		if err != nil {
			return Confirmation{}, err
		}
		if !sasMatched || !hostConfirmed {
			if err = h.db.CancelProvisionalPairing(display.PhoneDeviceID, spki); err != nil {
				return Confirmation{}, err
			}
			return Confirmation{}, ErrApproval
		}
		secret, err := p.private.Secret(p.challenge.PhoneNonce, display.TranscriptDigest)
		if err != nil {
			return Confirmation{}, err
		}
		defer clear(secret)
		if provisional {
			err = h.db.StageProvisionalPairing(display.PhoneDeviceID, spki, secret, display.TranscriptDigest, display.SAS, now, now.Add(recoveryWindow))
		} else {
			err = h.db.Pair(display.PhoneDeviceID, spki, secret, now)
		}
		if err != nil {
			return Confirmation{}, err
		}
		return display.confirmed(), nil
	}
	return Confirmation{}, ErrApproval
}
