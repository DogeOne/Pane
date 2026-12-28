package agent

import (
	"context"
	"encoding/json"
	"slices"
	"time"

	"pane/daemon/internal/crypto"
	"pane/daemon/internal/events"
	"pane/daemon/internal/idempotency"
)

type Approval struct {
	ApprovalID string    `json:"approvalId"`
	SessionID  string    `json:"sessionId"`
	Provider   string    `json:"provider"`
	Summary    string    `json:"summary"`
	Detail     string    `json:"detail"`
	CreatedAt  time.Time `json:"createdAt"`
	ExpiresAt  time.Time `json:"expiresAt"`
}

type DecisionRequest struct {
	ApprovalID     string `json:"approvalId"`
	Decision       string `json:"decision"`
	IdempotencyKey string `json:"idempotencyKey"`
}

type Decision struct {
	ApprovalID string `json:"approvalId"`
	Status     string `json:"status"`
}

type pending struct {
	Approval
	patch       patchKey
	session     *managed
	request     json.RawMessage
	allow, deny object
}

func (a *pending) target() idempotency.ApprovalTarget {
	return idempotency.ApprovalTarget{AgentInstance: a.session.instance, SessionID: a.SessionID, TurnID: a.session.turn, ApprovalID: a.ApprovalID, Version: 1, ExpiresAt: a.ExpiresAt.Format(time.RFC3339Nano)}
}

func (m *Manager) approvals(session string) []Approval {
	now := time.Now()
	list := []Approval{}
	for _, a := range m.pending {
		if (session == "" || a.SessionID == session) && now.Before(a.ExpiresAt) && a.session.ctx.Err() == nil {
			list = append(list, a.Approval)
		}
	}
	slices.SortFunc(list, func(a, b Approval) int { return a.CreatedAt.Compare(b.CreatedAt) })
	return list
}

// CheckApproval revalidates the full immutable target before catch-up replay.
// A restart, interrupted turn or settled claim invalidates the old alert.
func (m *Manager) CheckApproval(ctx context.Context, provider string, ref idempotency.ApprovalTarget) (idempotency.ApprovalTarget, bool, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	a := m.pending[ref.ApprovalID]
	if a == nil || provider != a.Provider || a.session.ctx.Err() != nil || !time.Now().Before(a.ExpiresAt) {
		return idempotency.ApprovalTarget{}, false, nil
	}
	return a.target(), true, ctx.Err()
}

func (s *managed) ask(id json.RawMessage, summary, detail string, allow, deny object) *events.Event {
	m := s.manager
	if len(id) == 0 || len(id) > 512 || string(id) == "null" {
		s.cancel()
		return nil
	}
	count := 0
	for _, a := range m.pending {
		if a.session == s {
			if string(a.request) == string(id) {
				return nil
			}
			count++
		}
	}
	// Never truncate the action being consented to or grant a persistent
	// permission when the CLI did not offer a one-time option.
	if s.turn == "" || s.Status == "interrupting" || count >= 16 || len(detail) > maxApprovalDetail || allow == nil {
		s.queue(object{"id": id, "result": deny})
		return nil
	}
	now := time.Now().UTC()
	a := &pending{Approval: Approval{ApprovalID: crypto.Nonce(), SessionID: s.SessionID, Provider: s.Provider, Summary: summary, Detail: detail, CreatedAt: now, ExpiresAt: now.Add(m.opts.ApprovalTTL)},
		session: s, request: id, allow: allow, deny: deny}
	m.pending[a.ApprovalID] = a
	s.Status = "awaiting_approval"
	s.changed()
	s.UpdatedAt = now
	target := a.target()
	return &events.Event{Agent: s.Provider, DedupeKey: ApprovalRequired + "_" + a.ApprovalID, EventType: ApprovalRequired, ApprovalRef: &target, Delivery: events.DirectOnly}
}

func (m *Manager) removeApproval(a *pending) {
	delete(m.pending, a.ApprovalID)
	s := a.session
	s.changed()
	s.UpdatedAt = time.Now().UTC()
	if s.Status == "awaiting_approval" && len(m.approvals(s.SessionID)) == 0 {
		s.Status = "running"
	}
}

// Caller holds mu from validation until queue admission. Expiry, interrupt,
// remote resolution and competing devices all contend on this same claim.
func (m *Manager) answer(id string, allow bool) bool {
	a := m.pending[id]
	m.removeApproval(a)
	result := a.deny
	if allow {
		result = a.allow
	}
	return a.session.queue(object{"id": a.request, "result": result})
}

func (m *Manager) Decide(ctx context.Context, device string, q DecisionRequest) (Decision, error) {
	if !crypto.ValidID(q.ApprovalID) || (q.Decision != "approve" && q.Decision != "reject") {
		return Decision{}, crypto.ErrWire
	}
	op := "approve"
	if q.Decision == "reject" {
		op = "deny"
	}
	body := idempotency.Body{Target: q.ApprovalID, Arguments: object{"decision": q.Decision}}
	return once(ctx, m, device, q.IdempotencyKey, op, body, nil, func() (Decision, error) {
		m.mu.Lock()
		defer m.mu.Unlock()
		if ctx.Err() != nil {
			return Decision{}, ErrUnavailable
		}
		a := m.pending[q.ApprovalID]
		if a == nil || a.session.ctx.Err() != nil {
			return Decision{}, ErrApprovalClosed
		}
		if !time.Now().Before(a.ExpiresAt) {
			m.answer(q.ApprovalID, false)
			return Decision{}, ErrApprovalClosed
		}
		if !m.answer(q.ApprovalID, q.Decision == "approve") {
			return Decision{}, ErrUnavailable
		}
		status := "approved"
		if q.Decision == "reject" {
			status = "rejected"
		}
		return Decision{q.ApprovalID, status}, nil
	})
}
