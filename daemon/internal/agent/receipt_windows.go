package agent

import (
	"context"
	"database/sql"
	"encoding/json/v2"
	"errors"
	"time"

	"pane/daemon/internal/crypto"
	"pane/daemon/internal/idempotency"
)

type retryKey struct{ device, key string }

// Serialize concurrent copies of one write until its durable receipt is
// available. Only live callers are tracked here. SQLite owns every result.
func (m *Manager) admit(ctx context.Context, k retryKey) (func(), error) {
	if !crypto.ValidID(k.device) || !crypto.ValidID(k.key) {
		return nil, crypto.ErrWire
	}
	for {
		m.mu.Lock()
		if m.ledger == nil || m.ctx.Err() != nil || ctx.Err() != nil {
			m.mu.Unlock()
			return nil, ErrUnavailable
		}
		pending := m.inflight[k]
		if pending == nil {
			pending = make(chan struct{})
			m.inflight[k] = pending
			m.workers.Add(1)
			m.mu.Unlock()
			return func() {
				m.mu.Lock()
				delete(m.inflight, k)
				close(pending)
				m.mu.Unlock()
				m.workers.Done()
			}, nil
		}
		m.mu.Unlock()
		select {
		case <-pending:
		case <-m.ctx.Done():
			return nil, ErrUnavailable
		case <-ctx.Done():
			return nil, ErrUnavailable
		}
	}
}

// On replay the live session, workspace or approval may no longer exist.
// Rebuild the digest from the caller's arguments and the original immutable
// approval target. The receipt holds the public response, including its
// bounded preview. Only the private history database holds full transcripts.
func once[T any](ctx context.Context, m *Manager, device, key, op string, body idempotency.Body, prepare func() error, effect func() (T, error)) (T, error) {
	var zero T
	done, err := m.admit(ctx, retryKey{device, key})
	if err != nil {
		return zero, err
	}
	defer done()
	b := idempotency.Binding{DeviceID: device, IdempotencyKey: key, OpType: op, IssuedAt: time.Now().UTC().Format(time.RFC3339Nano), TTLSeconds: 86400}
	prior, err := m.ledger.Lookup(ctx, device, b.Lookup())
	fresh := errors.Is(err, sql.ErrNoRows)
	if !fresh {
		if err != nil {
			return zero, ledgerError(err)
		}
		if prior.Binding.OpType != op {
			return zero, ErrConflict
		}
	} else if prepare != nil {
		if err = prepare(); err != nil {
			return zero, err
		}
	}
	if op == "approve" || op == "deny" {
		id := body.Target.(string)
		if fresh {
			m.mu.Lock()
			a := m.pending[id]
			if a != nil {
				target := a.target()
				b.ApprovalRef = &target
			}
			m.mu.Unlock()
			if a == nil {
				return zero, ErrApprovalClosed
			}
		} else {
			b.ApprovalRef = prior.Binding.ApprovalRef
			if b.ApprovalRef == nil || b.ApprovalRef.ApprovalID != id {
				return zero, ErrConflict
			}
		}
		body.Target = *b.ApprovalRef
	}
	b.PayloadDigest, err = body.Digest(op)
	if err != nil {
		return zero, crypto.ErrWire
	}
	var dispatchErr error
	raw, err := m.ledger.ExecuteAgent(ctx, device, b, body, m.verifyDecision, func() ([]byte, error) {
		result, e := effect()
		if e != nil {
			dispatchErr = e
			return nil, e
		}
		return crypto.Canonical(result)
	})
	if dispatchErr != nil {
		return zero, dispatchErr
	}
	if err != nil {
		return zero, ledgerError(err)
	}
	result, err := crypto.DecodeWire[T](raw)
	// An existing v1 receipt can predate the additive session fields. Only
	// allow this for stored session responses, never an inbound request.
	if session, ok := any(&result).(*AgentSession); ok && err != nil && !fresh {
		if json.Unmarshal(raw, session, json.RejectUnknownMembers(true)) == nil && crypto.ValidID(session.SessionID) && session.Source == "pane_managed" && (session.Provider == Codex || session.Provider == Antigravity) {
			return result, nil
		}
	}
	if err != nil {
		return zero, ErrConflict
	}
	return result, nil
}

// The authenticated decision is scoped to one still-pending approval. Check
// all six target fields in the same ledger transaction that claims it.
func (m *Manager) verifyDecision(ctx context.Context, ref idempotency.ApprovalTarget) (idempotency.ApprovalTarget, bool, bool, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	a := m.pending[ref.ApprovalID]
	if a == nil || a.session.ctx.Err() != nil || !time.Now().Before(a.ExpiresAt) || a.target() != ref {
		return idempotency.ApprovalTarget{}, false, false, nil
	}
	return ref, true, true, ctx.Err()
}

func ledgerError(err error) error {
	var rejection *idempotency.Rejection
	if errors.As(err, &rejection) {
		if rejection.Code == "already_claimed" || rejection.Code == "stale_approval" {
			return ErrApprovalClosed
		}
		return ErrConflict
	}
	if errors.Is(err, idempotency.ErrUnproven) {
		return ErrConflict
	}
	return ErrUnavailable
}
