package agent

import (
	"context"
	"database/sql"
	"errors"
	"path/filepath"
	"strings"

	"pane/daemon/internal/crypto"
	"pane/daemon/internal/idempotency"
)

// Target is a value snapshot. Session names and project labels are display
// hints only. An explicit create_task addresses a verified workspace with no
// session or turn. Other operations require both, even for an idle thread.
type Target struct {
	Agent         string `json:"agent"`
	AgentInstance string `json:"agentInstance"`
	Workspace     string `json:"workspace"`
	SessionID     string `json:"sessionId"`
	TurnID        string `json:"turnId"`
}

type Session struct {
	Target        Target
	Project, Name string
}

type Arguments struct {
	ExpectedTurnID string `json:"expectedTurnId,omitempty"`
	Text           string `json:"text,omitempty"`
	AttachmentID   string `json:"attachmentId,omitempty"`
}

type Write struct {
	Session   Session
	Arguments Arguments
}

// Body binds every effective argument, including the workspace for approvals.
// The operation ledger requires the six-field approval target by value.
func (w Write) Body(ref *idempotency.ApprovalTarget) idempotency.Body {
	if ref != nil {
		return idempotency.Body{Target: *ref, Arguments: struct {
			Target    Target    `json:"session"`
			Arguments Arguments `json:"arguments"`
		}{w.Session.Target, w.Arguments}}
	}
	return idempotency.Body{Target: w.Session.Target, Arguments: w.Arguments}
}

// Fallback is for an authorized local UI only. Never log the display names
// or launch a client automatically. The URL is guidance, not a deep link.
type Fallback struct {
	Reason        string `json:"reason"`
	OfficialGuide string `json:"officialGuide"`
	Alternative   Status `json:"alternative"`
	Project       string `json:"project"`
	SessionName   string `json:"sessionName"`
}

func (f *Fallback) Error() string { return f.Reason }

func (a *adapter) fallback(s Session, reason string) *Fallback {
	guide := "https://learn.chatgpt.com/docs/remote-connections"
	if a.name == Antigravity {
		guide = "https://antigravity.google/docs/remote-control/"
	}
	return &Fallback{reason, guide, RemoteDesktop, s.Project, s.Name}
}

// Only a trusted integration with conditional submission may implement this
// interface. No CLI probe installs one. Inspect must verify ownership for the
// current account and operation. SubmitIfCurrent must atomically enforce the
// exact target, turn, capability and (if present) pending approval version,
// returning Uncertain for any ambiguous receipt. It must never fork/resume a
// different session or create one to recover from a failed continuation.
type desktop interface {
	// Support checks the trusted integration's capabilities independently
	// of the mutable current turn. Only fresh writes need a live target.
	Support() (source string, caps Capabilities)
	Inspect(context.Context, Target, string) (Target, error)
	CheckApproval(context.Context, idempotency.ApprovalTarget) (idempotency.ApprovalTarget, bool, bool, error)
	SubmitIfCurrent(context.Context, submission) (idempotency.State, error)
}

type submission struct {
	OpType      string
	Method      string
	Target      Target
	Arguments   Arguments
	ApprovalRef *idempotency.ApprovalTarget
}

func (s submission) allowed(c Capabilities) bool {
	switch s.OpType {
	case "send_message":
		return c.ContinueSession == NativeApp
	case "send_attachment":
		return c.SendAttachment == NativeApp
	case "approve", "deny":
		return c.Approval == NativeApp
	case "interrupt":
		return c.Interrupt == NativeApp
	case "create_task":
		return c.CreateTask == NativeApp
	}
	return false
}

func (a *adapter) prepare(w Write, b idempotency.Binding) (submission, bool) {
	t, args := w.Session.Target, w.Arguments
	s := submission{OpType: b.OpType, Target: t, Arguments: args, ApprovalRef: b.ApprovalRef}
	if t.Agent != a.name || !crypto.ValidID(t.AgentInstance) || !filepath.IsAbs(t.Workspace) ||
		filepath.Clean(t.Workspace) != t.Workspace || strings.ContainsRune(t.Workspace, 0) {
		return s, false
	}
	if b.OpType == "create_task" {
		if a.name == Antigravity {
			s.Method = "new-conversation"
		}
		return s, t.SessionID == "" && t.TurnID == "" && args.ExpectedTurnID == "" &&
			args.AttachmentID == "" && strings.TrimSpace(args.Text) != ""
	}
	if !crypto.ValidID(t.SessionID) || !crypto.ValidID(t.TurnID) {
		return s, false
	}
	if args.ExpectedTurnID != "" && args.ExpectedTurnID != t.TurnID {
		return s, false
	}
	switch b.OpType {
	case "send_message":
		if a.name == Codex {
			s.Method = "turn/steer"
			if args.ExpectedTurnID != t.TurnID {
				return s, false
			}
		} else {
			s.Method = "send-message"
		}
		return s, args.AttachmentID == "" && strings.TrimSpace(args.Text) != ""
	case "send_attachment":
		return s, crypto.ValidID(args.AttachmentID) && args.Text == ""
	case "interrupt":
		return s, args == (Arguments{})
	case "approve", "deny":
		ref := b.ApprovalRef
		return s, args == (Arguments{}) && ref != nil && ref.AgentInstance == t.AgentInstance &&
			ref.SessionID == t.SessionID && ref.TurnID == t.TurnID
	}
	return s, false
}

// Write is called after authentication and per-operation authorization.
// Neither the phone nor Probe can supply live capability evidence.
func (a *adapter) Write(ctx context.Context, l *idempotency.Ledger, device string, b idempotency.Binding, w Write) (idempotency.Record, error) {
	var zero idempotency.Record
	if b.ApprovalRef != nil {
		ref := *b.ApprovalRef
		b.ApprovalRef = &ref
	}
	s, ok := a.prepare(w, b)
	if !ok {
		return zero, a.fallback(w.Session, "target_unconfirmed")
	}
	if a.live == nil || l == nil {
		return zero, a.fallback(w.Session, "capability_unverified")
	}
	if b.DeviceID != device || b.Validate() != nil {
		return zero, crypto.ErrWire
	}
	source, caps := a.live.Support()
	// ACP cannot load desktop-saved sessions, even if a CLI reports matching IDs.
	if (a.name == Codex && source != "app-server") || (a.name == Antigravity && source != "agentapi") ||
		!s.allowed(caps) {
		return zero, a.fallback(w.Session, "capability_unverified")
	}
	// Lookup only distinguishes an unseen key. Never return its record
	// directly: Execute verifies the effective body, digest, reference and
	// deadlines against the durable reservation even on a retry.
	_, err := l.Lookup(ctx, device, b.Lookup())
	if errors.Is(err, sql.ErrNoRows) {
		target, inspectErr := a.live.Inspect(ctx, s.Target, s.OpType)
		if inspectErr != nil || target != s.Target {
			// A concurrent submission can advance the turn during Inspect.
			_, err = l.Lookup(ctx, device, b.Lookup())
			if errors.Is(err, sql.ErrNoRows) {
				return zero, a.fallback(w.Session, "target_unconfirmed")
			}
		} else {
			err = nil
		}
	}
	if err != nil {
		return zero, err
	}
	return l.Execute(ctx, device, b, w.Body(b.ApprovalRef), a.live.CheckApproval, func(ctx context.Context) (idempotency.State, error) {
		return a.live.SubmitIfCurrent(ctx, s)
	})
}
