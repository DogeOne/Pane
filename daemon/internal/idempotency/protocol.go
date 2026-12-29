// Package idempotency reserves authenticated operations before submitting
// effects. The dispatcher must also authorize each call, including lookups.
package idempotency

import (
	"errors"
	"time"

	"pane/daemon/internal/crypto"
)

type ApprovalTarget struct {
	AgentInstance string `json:"agentInstance"`
	SessionID     string `json:"sessionId"`
	TurnID        string `json:"turnId"`
	ApprovalID    string `json:"approvalId"`
	Version       int64  `json:"version"`
	ExpiresAt     string `json:"expiresAt"`
}

type Binding struct {
	IdempotencyKey string          `json:"idempotencyKey"`
	DeviceID       string          `json:"deviceId"`
	OpType         string          `json:"opType"`
	PayloadDigest  string          `json:"payloadDigest"`
	IssuedAt       string          `json:"issuedAt"`
	TTLSeconds     int64           `json:"ttlSeconds"`
	ApprovalRef    *ApprovalTarget `json:"approvalRef,omitempty"`
}

func (b Binding) Validate() error {
	if !crypto.ValidID(b.DeviceID) || !crypto.ValidID(b.IdempotencyKey) || !crypto.ValidDigest(b.PayloadDigest) ||
		b.TTLSeconds < 1 || b.TTLSeconds > crypto.MaxSafeInteger {
		return crypto.ErrWire
	}
	if _, err := crypto.ParseUTC(b.IssuedAt); err != nil {
		return crypto.ErrWire
	}
	a := b.ApprovalRef
	switch b.OpType {
	case "approve", "deny":
		if a == nil || !crypto.ValidID(a.AgentInstance) || !crypto.ValidID(a.SessionID) ||
			!crypto.ValidID(a.TurnID) || !crypto.ValidID(a.ApprovalID) || a.Version < 1 || a.Version > crypto.MaxSafeInteger {
			return crypto.ErrWire
		}
		if _, err := crypto.ParseUTC(a.ExpiresAt); err != nil {
			return crypto.ErrWire
		}
	case "mkdir", "rename", "copy", "move", "recycle", "upload_commit", "create_task", "send_message", "send_attachment", "interrupt":
		if a != nil {
			return crypto.ErrWire
		}
	default:
		return crypto.ErrWire
	}
	return nil
}

func (b Binding) expiry() time.Time {
	issued, _ := crypto.ParseUTC(b.IssuedAt)
	// The schema permits TTLs larger than time.Duration.
	return time.Unix(issued.Unix()+b.TTLSeconds, int64(issued.Nanosecond()))
}

func (b Binding) expired(now time.Time) bool { return !now.Before(b.expiry()) }

func (a *ApprovalTarget) expired(now time.Time) bool {
	if a == nil {
		return false
	}
	expiry, err := crypto.ParseUTC(a.ExpiresAt)
	return err != nil || !now.Before(expiry)
}

// Body is built from the actual effective parameters, never the peer digest.
// For approve/deny the complete approvalRef is the target.
type Body struct {
	Target    any
	Arguments any
}

func (body Body) Digest(op string) (string, error) {
	if body.Target == nil || body.Arguments == nil {
		return "", crypto.ErrWire
	}
	return crypto.Digest(map[string]any{"opType": op, "target": body.Target, "arguments": body.Arguments})
}

type State string

const (
	Pending   State = "pending"
	Succeeded State = "succeeded"
	Failed    State = "failed"
	Uncertain State = "uncertain"
)

type Record struct {
	Kind    string  `json:"kind"`
	Binding Binding `json:"binding"`
	State   State   `json:"state"`
}
type Lookup struct {
	Kind           string `json:"kind"`
	DeviceID       string `json:"deviceId"`
	IdempotencyKey string `json:"idempotencyKey"`
}
type Rejection struct {
	Kind           string `json:"kind"`
	DeviceID       string `json:"deviceId"`
	IdempotencyKey string `json:"idempotencyKey"`
	Code           string `json:"code"`
}

func (e *Rejection) Error() string { return e.Code }
func (q Lookup) reject(code string) error {
	return &Rejection{"rejection", q.DeviceID, q.IdempotencyKey, code}
}
func (q Lookup) check(device string) error {
	if q.Kind != "lookup" || !crypto.ValidID(q.DeviceID) || !crypto.ValidID(q.IdempotencyKey) {
		return crypto.ErrWire
	}
	if q.DeviceID != device {
		return q.reject("device_mismatch")
	}
	return nil
}
func (b Binding) Lookup() Lookup { return Lookup{"lookup", b.DeviceID, b.IdempotencyKey} }

var ErrUnproven = errors.New("external result unproven")
