package signaling

import (
	"errors"
	"time"

	"connect/daemon/internal/crypto"
)

const (
	Initiator   = "initiator"
	Responder   = "responder"
	maxLifetime = 2 * time.Minute
	futureSkew  = 10 * time.Second
)

var (
	ErrSignature = errors.New("invalid signal signature")
	ErrDirection = errors.New("wrong endpoint or role")
	ErrLifetime  = errors.New("invalid signal lifetime")
	ErrSession   = errors.New("unbound or expired negotiation")
)

type SignedSignal struct {
	Kind      string  `json:"kind"`
	Content   Content `json:"content"`
	Signature string  `json:"signature"`
}

type Content struct {
	Kind              string        `json:"kind"`
	SessionID         string        `json:"sessionId"`
	SenderDeviceID    string        `json:"senderDeviceId"`
	RecipientDeviceID string        `json:"recipientDeviceId"`
	SenderRole        string        `json:"senderRole"`
	RecipientRole     string        `json:"recipientRole"`
	Nonce             string        `json:"nonce"`
	OfferNonce        string        `json:"offerNonce"`
	IssuedAt          string        `json:"issuedAt"`
	ExpiresAt         string        `json:"expiresAt"`
	DTLSFingerprints  []Fingerprint `json:"dtlsFingerprints"`
	SDP               string        `json:"sdp,omitempty"`
	OfferDigest       string        `json:"offerDigest,omitempty"`
	AnswerNonce       string        `json:"answerNonce,omitempty"`
	AnswerDigest      string        `json:"answerDigest,omitempty"`
	Candidate         string        `json:"candidate,omitempty"`
	SDPMid            string        `json:"sdpMid,omitempty"`
	SDPMLineIndex     *int64        `json:"sdpMLineIndex,omitempty"`
}

func (c Content) lifetime(now time.Time) (time.Time, error) {
	issued, err := crypto.ParseUTC(c.IssuedAt)
	expires, expiryErr := crypto.ParseUTC(c.ExpiresAt)
	if err != nil || expiryErr != nil || !expires.After(now) || issued.After(now.Add(futureSkew)) ||
		!expires.After(issued) || expires.Sub(issued) > maxLifetime {
		return time.Time{}, ErrLifetime
	}
	return expires, nil
}

func (c Content) validate() (*sdpBinding, error) {
	if !crypto.ValidID(c.SessionID) || !crypto.ValidNonce(c.Nonce) || !crypto.ValidNonce(c.OfferNonce) ||
		c.Nonce == c.OfferNonce || c.Nonce == c.AnswerNonce {
		return nil, crypto.ErrWire
	}
	if !(c.SenderRole == Initiator && c.RecipientRole == Responder ||
		c.SenderRole == Responder && c.RecipientRole == Initiator) {
		return nil, ErrDirection
	}
	if c.Kind != "offer" && (!crypto.ValidDigest(c.OfferDigest) || !crypto.ValidNonce(c.AnswerNonce) || c.AnswerNonce == c.OfferNonce) {
		return nil, crypto.ErrWire
	}
	fp, err := declared(c.DTLSFingerprints)
	if err != nil {
		return nil, err
	}
	switch c.Kind {
	case "offer":
		if c.SenderRole != Initiator {
			return nil, ErrDirection
		}
		if c.OfferDigest != "" || c.AnswerNonce != "" {
			return nil, crypto.ErrWire
		}
	case "answer":
		if c.SenderRole != Responder {
			return nil, ErrDirection
		}
	case "candidate":
		if c.SDP != "" || !crypto.ValidDigest(c.AnswerDigest) || c.SDPMid == "" || c.SDPMLineIndex == nil ||
			*c.SDPMLineIndex < 0 || *c.SDPMLineIndex > crypto.MaxSafeInteger {
			return nil, crypto.ErrWire
		}
		if !validCandidate(c.Candidate) {
			return nil, ErrCandidate
		}
		return &sdpBinding{declared: fp}, nil
	default:
		return nil, crypto.ErrWire
	}
	if c.SDP == "" || c.AnswerDigest != "" || c.Candidate != "" || c.SDPMid != "" || c.SDPMLineIndex != nil {
		return nil, crypto.ErrWire
	}
	return checkSDP(c.SDP, fp, c.Kind)
}
