package signaling

import (
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/x509"
	"maps"
	"sync"
	"time"

	"connect/daemon/internal/crypto"
	"connect/daemon/internal/store"
)

type description struct {
	sender, nonce, digest string
	binding               *sdpBinding
}

type negotiation struct {
	peerID        string
	offer, answer description
	expires       time.Time
}

type Service struct {
	db       *store.Store
	now      func() time.Time
	mu       sync.Mutex
	sessions map[string]negotiation
}

func NewService(db *store.Store) *Service {
	return &Service{db: db, now: time.Now, sessions: make(map[string]negotiation)}
}

// Sign also records the local half of the negotiation. For answers and
// candidates supply the hashes and nonces of the accepted signed messages.
func (s *Service) Sign(c Content) (SignedSignal, error) {
	if c.SenderDeviceID != s.db.LocalID() || c.RecipientDeviceID == s.db.LocalID() {
		return SignedSignal{}, ErrDirection
	}
	if c.Nonce == "" {
		c.Nonce = crypto.Nonce()
	}
	if c.Kind == "offer" && c.OfferNonce == "" {
		c.OfferNonce = crypto.Nonce()
	}
	if c.Kind == "answer" && c.AnswerNonce == "" {
		c.AnswerNonce = crypto.Nonce()
	}
	data, err := crypto.Canonical(c)
	if err != nil {
		return SignedSignal{}, err
	}
	sig := SignedSignal{"signed_signal", c, s.db.Identity().Sign(data)}
	if err = s.accept(sig, c.RecipientDeviceID); err != nil {
		return SignedSignal{}, err
	}
	return sig, nil
}

// Verify accepts only incoming wire messages from the expected peer. Never
// infer the expected sender from an unauthenticated message.
func (s *Service) Verify(expectedSender string, wire []byte) (Content, error) {
	sig, err := crypto.DecodeWire[SignedSignal](wire)
	if err != nil || sig.Kind != "signed_signal" {
		return Content{}, crypto.ErrWire
	}
	c := sig.Content
	if c.SenderDeviceID != expectedSender || expectedSender == s.db.LocalID() || c.RecipientDeviceID != s.db.LocalID() {
		return Content{}, ErrDirection
	}
	peer, err := s.db.Peer(expectedSender)
	if err != nil {
		return Content{}, err
	}
	data, err := crypto.Canonical(c)
	if err != nil || !crypto.Verify(peer.SPKI, data, sig.Signature) {
		return Content{}, ErrSignature
	}
	if err = s.accept(sig, expectedSender); err != nil {
		return Content{}, err
	}
	return c, nil
}

func (s *Service) accept(sig SignedSignal, peer string) error {
	c := sig.Content
	binding, err := c.validate()
	if err != nil {
		return err
	}
	digest, err := crypto.Digest(sig)
	if err != nil {
		return err
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	now := s.now()
	expiry, err := c.lifetime(now)
	if err != nil {
		return err
	}
	seen, err := s.db.Seen(c.SenderDeviceID, c.Nonce, now)
	if err != nil {
		return err
	}
	if seen {
		return store.ErrReplay
	}
	for id, n := range s.sessions {
		if !n.expires.After(now) {
			delete(s.sessions, id)
		}
	}
	n, exists := s.sessions[c.SessionID]
	if c.Kind == "offer" {
		if exists {
			return ErrSession
		}
		n = negotiation{
			peerID: peer, expires: expiry,
			offer: description{c.SenderDeviceID, c.OfferNonce, digest, binding},
		}
	} else {
		if !exists || n.peerID != peer || c.OfferNonce != n.offer.nonce || c.OfferDigest != n.offer.digest {
			return ErrSession
		}
		if c.Kind == "answer" {
			if n.answer.sender != "" || c.RecipientDeviceID != n.offer.sender {
				return ErrSession
			}
			// Fingerprint inheritance is valid only within a group that
			// both descriptions negotiated. Check it before RecordNonce.
			if !binding.answers(n.offer.binding) {
				return ErrSession
			}
			n.answer = description{c.SenderDeviceID, c.AnswerNonce, digest, binding}
			if expiry.Before(n.expires) {
				n.expires = expiry
			}
		} else {
			if n.answer.sender == "" || c.AnswerNonce != n.answer.nonce || c.AnswerDigest != n.answer.digest {
				return ErrSession
			}
			sender := n.offer
			if c.SenderRole == Responder {
				sender = n.answer
			}
			if c.SenderDeviceID != sender.sender {
				return ErrDirection
			}
			if !maps.Equal(binding.declared, sender.binding.declared) {
				return ErrFingerprint
			}
			if !n.offer.binding.acceptsCandidate(c.SDPMid, *c.SDPMLineIndex) ||
				!n.answer.binding.acceptsCandidate(c.SDPMid, *c.SDPMLineIndex) {
				return ErrCandidate
			}
		}
	}
	// Session state changes only after successful durable nonce insertion.
	if err = s.db.RecordNonce(peer, c.SenderDeviceID, c.Nonce, now, expiry.Add(futureSkew)); err != nil {
		return err
	}
	s.sessions[c.SessionID] = n
	return nil
}

// VerifyHandshakeDTLSFingerprint must pass for every actual DTLS transport
// before admitting data. Only the remote role can satisfy the local gate.
func (s *Service) VerifyHandshakeDTLSFingerprint(sessionID, peerRole string, actualCertDER []byte) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	n, ok := s.sessions[sessionID]
	if !ok || n.answer.sender == "" || !n.expires.After(s.now()) {
		return ErrSession
	}
	var d description
	switch peerRole {
	case Initiator:
		d = n.offer
	case Responder:
		d = n.answer
	default:
		return ErrDirection
	}
	if d.sender != n.peerID {
		return ErrDirection
	}
	if !d.binding.effective[crypto.SHA256(actualCertDER)] {
		return ErrFingerprint
	}
	cert, err := x509.ParseCertificate(actualCertDER)
	if err != nil {
		return ErrFingerprint
	}
	key, ok := cert.PublicKey.(*ecdsa.PublicKey)
	if !ok || key.Curve != elliptic.P256() {
		return ErrFingerprint
	}
	_, err = s.db.Peer(n.peerID)
	return err
}
