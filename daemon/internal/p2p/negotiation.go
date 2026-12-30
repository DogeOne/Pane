package p2p

import (
	"context"
	"strings"
	"time"

	"github.com/pion/webrtc/v4"
	"pane/daemon/internal/crypto"
	"pane/daemon/internal/signaling"
)

func Dial(ctx context.Context, c Config) (*Bridge, error) {
	return dial(ctx, c, schedulerLabel)
}

// DialTunnel negotiates a byte stream for TLS instead of scheduler frames.
func DialTunnel(ctx context.Context, c Config) (*Bridge, error) {
	return dial(ctx, c, tunnelLabel)
}

func dial(ctx context.Context, c Config, label string) (*Bridge, error) {
	b, err := newBridge(ctx, c, crypto.Nonce(), signaling.Initiator, signaling.NewService(c.DB))
	if err != nil {
		return nil, err
	}
	dc, err := b.pc.CreateDataChannel(label, nil)
	if err == nil {
		b.attach(dc)
		var desc webrtc.SessionDescription
		desc, err = b.pc.CreateOffer(nil)
		if err == nil {
			err = b.describe(desc)
		}
	}
	if err != nil {
		b.Close()
		return nil, err
	}
	return b, nil
}

// Accept authenticates an offer and records its nonce before starting ICE.
func Accept(ctx context.Context, c Config, wire []byte) (*Bridge, error) {
	service := signaling.NewService(c.DB)
	sig, err := crypto.DecodeWire[signaling.SignedSignal](wire)
	if err != nil || sig.Content.Kind != "offer" {
		return nil, signaling.ErrSession
	}
	offer, err := service.Verify(c.Peer, wire)
	if err != nil {
		return nil, err
	}
	b, err := newBridge(ctx, c, offer.SessionID, signaling.Responder, service)
	if err != nil {
		return nil, err
	}
	b.offer = sig
	if err = b.pc.SetRemoteDescription(webrtc.SessionDescription{Type: webrtc.SDPTypeOffer, SDP: offer.SDP}); err == nil {
		var desc webrtc.SessionDescription
		desc, err = b.pc.CreateAnswer(nil)
		if err == nil {
			err = b.describe(desc)
		}
	}
	if err != nil {
		b.Close()
		return nil, err
	}
	close(b.negotiated)
	return b, nil
}

func (b *Bridge) content(kind string) (signaling.Content, error) {
	now := time.Now().UTC()
	c := signaling.Content{Kind: kind, SessionID: b.session, SenderDeviceID: b.cfg.DB.LocalID(), RecipientDeviceID: b.cfg.Peer,
		SenderRole: b.role, RecipientRole: b.remoteRole, IssuedAt: now.Format(time.RFC3339Nano), ExpiresAt: now.Add(90 * time.Second).Format(time.RFC3339Nano)}
	var err error
	if kind != "offer" {
		c.OfferNonce = b.offer.Content.OfferNonce
		c.OfferDigest, err = crypto.Digest(b.offer)
		if err != nil {
			return c, err
		}
	}
	if kind == "candidate" {
		c.AnswerNonce = b.answer.Content.AnswerNonce
		c.AnswerDigest, err = crypto.Digest(b.answer)
		c.DTLSFingerprints = b.offer.Content.DTLSFingerprints
		if b.role == signaling.Responder {
			c.DTLSFingerprints = b.answer.Content.DTLSFingerprints
		}
	}
	return c, err
}

func (b *Bridge) describe(desc webrtc.SessionDescription) error {
	c, err := b.content(desc.Type.String())
	if err != nil {
		return err
	}
	c.SDP = desc.SDP
	for line := range strings.SplitSeq(c.SDP, "\n") {
		if value, ok := strings.CutPrefix(line, "a=fingerprint:sha-256 "); ok {
			pin := strings.ToLower(strings.ReplaceAll(strings.TrimSpace(value), ":", ""))
			c.DTLSFingerprints = []signaling.Fingerprint{{Algorithm: "sha-256", Value: pin}}
			break
		}
	}
	sig, err := b.service.Sign(c)
	if err != nil {
		return err
	}
	if c.Kind == "offer" {
		b.offer = sig
	} else {
		b.answer = sig
	}
	if err = b.pc.SetLocalDescription(desc); err != nil {
		return err
	}
	return b.cfg.Mailbox.Post(b.ctx, b.cfg.Channel, sig)
}

// Handle serializes verification and application of trickled ICE across
// mailbox rotations. Offers go to Accept, never into a running session.
func (b *Bridge) Handle(wire []byte) error {
	b.handleMu.Lock()
	defer b.handleMu.Unlock()
	sig, err := crypto.DecodeWire[signaling.SignedSignal](wire)
	if err != nil || sig.Content.SessionID != b.session || b.ctx.Err() != nil || sig.Content.Kind == "offer" {
		return signaling.ErrSession
	}
	c, err := b.service.Verify(b.cfg.Peer, wire)
	if err != nil {
		return err
	}
	switch c.Kind {
	case "answer":
		if err = b.pc.SetRemoteDescription(webrtc.SessionDescription{Type: webrtc.SDPTypeAnswer, SDP: c.SDP}); err != nil {
			b.cancel()
			return err
		}
		b.answer = sig
		close(b.negotiated)
		return nil
	case "candidate":
		index := uint16(*c.SDPMLineIndex)
		return b.pc.AddICECandidate(webrtc.ICECandidateInit{Candidate: c.Candidate, SDPMid: &c.SDPMid, SDPMLineIndex: &index})
	}
	return signaling.ErrSession
}

// The v1 signature binds candidates to BOTH transcript digests. Do not send
// any ICE callbacks until the answer has passed verification on this side.
func (b *Bridge) publishCandidates() {
	select {
	case <-b.ctx.Done():
		return
	case <-b.negotiated:
	}
	for {
		select {
		case <-b.ctx.Done():
			return
		case candidate := <-b.localCandidates:
			if candidate.SDPMid == nil || candidate.SDPMLineIndex == nil {
				b.cancel()
				return
			}
			c, err := b.content("candidate")
			if err != nil {
				b.cancel()
				return
			}
			index := int64(*candidate.SDPMLineIndex)
			c.Candidate, c.SDPMid, c.SDPMLineIndex = candidate.Candidate, *candidate.SDPMid, &index
			sig, err := b.service.Sign(c)
			if err != nil || b.cfg.Mailbox.Post(b.ctx, b.cfg.Channel, sig) != nil {
				b.cancel()
				return
			}
		}
	}
}
