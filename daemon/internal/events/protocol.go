// Package events implements the per-device, direct-only notification feed.
package events

import (
	"encoding/json/v2"

	"pane/daemon/internal/crypto"
	"pane/daemon/internal/idempotency"
)

const (
	DirectOnly       = "direct_only"
	Completed        = "completed"
	AwaitingReply    = "awaiting_reply"
	AwaitingApproval = "awaiting_approval"
)

// Event is supplied by the local producer. The ledger owns the sequence,
// timestamp and event ID. The delivery policy must be explicit.
type Event struct {
	Agent          string                      `json:"agent"`
	DedupeKey      string                      `json:"dedupeKey"`
	EventType      string                      `json:"eventType"`
	ApprovalRef    *idempotency.ApprovalTarget `json:"approvalRef,omitempty"`
	Delivery       string                      `json:"delivery"`
	ThirdPartyPush bool                        `json:"thirdPartyPush"`
	SignalingRelay bool                        `json:"signalingRelay"`
}

func (e Event) valid() bool {
	if (e.Agent != "codex" && e.Agent != "antigravity") || !crypto.ValidID(e.DedupeKey) ||
		e.Delivery != DirectOnly || e.ThirdPartyPush || e.SignalingRelay {
		return false
	}
	switch e.EventType {
	case Completed, AwaitingReply:
		return e.ApprovalRef == nil
	case AwaitingApproval:
		a := e.ApprovalRef
		if a == nil || !crypto.ValidID(a.AgentInstance) || !crypto.ValidID(a.SessionID) || !crypto.ValidID(a.TurnID) ||
			!crypto.ValidID(a.ApprovalID) || a.Version < 1 || a.Version > crypto.MaxSafeInteger {
			return false
		}
		_, err := crypto.ParseUTC(a.ExpiresAt)
		return err == nil
	}
	return false
}

type Notification struct {
	Kind       string `json:"kind"`
	Seq        int64  `json:"seq"`
	EventID    string `json:"eventId"`
	OccurredAt string `json:"occurredAt"`
	Event
}

func (n Notification) valid() bool {
	_, err := crypto.ParseUTC(n.OccurredAt)
	return err == nil && n.Kind == "notification" && n.Seq >= 1 && n.Seq <= crypto.MaxSafeInteger &&
		crypto.ValidID(n.EventID) && n.Event.valid()
}

type notificationWire Notification

func (n Notification) MarshalJSON() ([]byte, error) {
	if !n.valid() {
		return nil, crypto.ErrWire
	}
	return json.Marshal(notificationWire(n))
}

func (n *Notification) UnmarshalJSON(data []byte) error {
	value, err := crypto.DecodeWire[notificationWire](data)
	if err != nil || !Notification(value).valid() {
		return crypto.ErrWire
	}
	*n = Notification(value)
	return nil
}

// CatchUpRequest is the only v1 catch_up payload. Each response notification
// is a separate control message. Batch metadata never extends the wire schema.
type CatchUpRequest struct {
	Kind     string `json:"kind"`
	SinceSeq int64  `json:"sinceSeq"`
}

type requestWire CatchUpRequest

func (r CatchUpRequest) valid() bool {
	return r.Kind == "catch_up" && r.SinceSeq >= 0 && r.SinceSeq <= crypto.MaxSafeInteger
}

func (r CatchUpRequest) MarshalJSON() ([]byte, error) {
	if !r.valid() {
		return nil, crypto.ErrWire
	}
	return json.Marshal(requestWire(r))
}

func (r *CatchUpRequest) UnmarshalJSON(data []byte) error {
	value, err := crypto.DecodeWire[requestWire](data)
	if err != nil || !CatchUpRequest(value).valid() {
		return crypto.ErrWire
	}
	*r = CatchUpRequest(value)
	return nil
}
