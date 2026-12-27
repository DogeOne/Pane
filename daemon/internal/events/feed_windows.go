package events

import (
	"context"
	"errors"
	"slices"
	"time"

	"pane/daemon/internal/crypto"
	"pane/daemon/internal/idempotency"
	"pane/daemon/internal/netguard"
)

// ApprovalChecker is a read, never a claim or a user verification. Query
// the owning agent for the live version and whether it is still pending.
type ApprovalChecker func(context.Context, string, idempotency.ApprovalTarget) (live idempotency.ApprovalTarget, pending bool, err error)

func current(ctx context.Context, n Notification, check ApprovalChecker) bool {
	if n.ApprovalRef == nil {
		return true
	}
	if check == nil {
		return false
	}
	live, pending, err := check(ctx, n.Agent, *n.ApprovalRef)
	return err == nil && pending && live == *n.ApprovalRef
}

// Batch and Item are local response metadata. Only Notification goes into
// an agent-events control envelope. The cursor covers suppressed rows too.
type Batch struct {
	LatestSeq         int64  `json:"latestSeq"`
	HistoryIncomplete bool   `json:"historyIncomplete"`
	Items             []Item `json:"items"`
}
type Item struct {
	Notification Notification `json:"notification"`
	Delayed      bool         `json:"delayed"`
}

func (l *Ledger) snapshot(ctx context.Context, since int64) (Batch, error) {
	tx, err := l.db.BeginTx(ctx, nil)
	if err != nil {
		return Batch{}, err
	}
	defer tx.Rollback()
	c, err := l.prune(ctx, tx, l.now())
	if err != nil {
		return Batch{}, err
	}
	// A cursor at the deletion boundary already covers every pruned row.
	gap := since > c.latest || since < c.pruned
	result := Batch{LatestSeq: c.latest, HistoryIncomplete: gap}
	rows, err := tx.QueryContext(ctx, "SELECT seq,payload FROM notifications WHERE seq>? ORDER BY seq", since)
	if err != nil {
		return Batch{}, err
	}
	defer rows.Close()
	for rows.Next() {
		n, err := read(rows)
		if err != nil {
			return Batch{}, err
		}
		result.Items = append(result.Items, Item{Notification: n, Delayed: true})
	}
	if err = rows.Err(); err != nil {
		return Batch{}, err
	}
	if err = tx.Commit(); err != nil {
		return Batch{}, err
	}
	return result, nil
}

func unexpired(n Notification, now time.Time) bool {
	if n.ApprovalRef == nil {
		return true
	}
	until, err := crypto.ParseUTC(n.ApprovalRef.ExpiresAt)
	return err == nil && now.Before(until)
}

func (l *Ledger) CatchUp(ctx context.Context, sinceSeq int64, check ApprovalChecker) (Batch, error) {
	if sinceSeq < 0 || sinceSeq > crypto.MaxSafeInteger {
		return Batch{}, crypto.ErrWire
	}
	b, err := l.snapshot(ctx, sinceSeq)
	if err != nil {
		return Batch{}, err
	}
	// No SQLite transaction or connection is held during agent I/O.
	kept := b.Items[:0]
	for _, item := range b.Items {
		if err := ctx.Err(); err != nil {
			return Batch{}, err
		}
		if current(ctx, item.Notification, check) {
			kept = append(kept, item)
		}
	}
	if err := ctx.Err(); err != nil {
		return Batch{}, err
	}
	// Recheck even the first expiry after the last potentially slow query.
	clear(b.Items[len(kept):])
	now := l.now()
	b.Items = slices.DeleteFunc(kept, func(item Item) bool { return !unexpired(item.Notification, now) })
	return b, nil
}

// Direct is provided by an authenticated transport. Send must honor the
// permit context throughout I/O. A failed send is recovered through CatchUp.
type Direct struct {
	DeviceID      string
	Guard         *netguard.Guard
	CheckApproval ApprovalChecker
	Send          func(context.Context, Notification) error
}

var ErrOffline = errors.New("no authorized direct connection")
var ErrStale = errors.New("approval no longer verifiably pending")

// PublishDirect serializes live sends for this device in commit order.
// Only registration is serialized with the commit. No database transaction
// or mutex is held during an authority check or transport call.
func (l *Ledger) PublishDirect(ctx context.Context, e Event, d Direct) (Notification, error) {
	ctx, done, err := l.admitDelivery(ctx, d.DeviceID)
	if err != nil {
		return Notification{}, err
	}
	defer done()
	l.liveMu.Lock()
	n, fresh, err := l.Publish(ctx, e)
	if !fresh || err != nil {
		l.liveMu.Unlock()
		return n, err
	}
	ready := make(chan struct{})
	entry := l.live.PushBack(ready)
	if l.live.Front() == entry {
		close(ready)
	}
	l.liveMu.Unlock()

	// A canceled waiter can unlink itself without letting later sends
	// overtake the head. Every outcome at the head releases its successor.
	defer func() {
		l.liveMu.Lock()
		defer l.liveMu.Unlock()
		if l.live.Front() == entry && entry.Next() != nil {
			close(entry.Next().Value.(chan struct{}))
		}
		l.live.Remove(entry)
	}()
	select {
	case <-ctx.Done():
		return n, ctx.Err()
	case <-ready:
		return n, l.sendDirect(ctx, n, d)
	}
}

// SendDirect gates each individual replay. Resolve the ID in this device's
// retained log, never forward a caller-supplied or other device's payload.
func (l *Ledger) SendDirect(ctx context.Context, n Notification, d Direct) error {
	ctx, done, err := l.admitDelivery(ctx, d.DeviceID)
	if err != nil {
		return err
	}
	defer done()
	return l.sendDirect(ctx, n, d)
}

// Both entry points already hold one delivery slot through the final send.
func (l *Ledger) sendDirect(ctx context.Context, n Notification, d Direct) error {
	if d.DeviceID == "" {
		return ErrOffline
	}
	if !n.valid() {
		return crypto.ErrWire
	}
	stored, err := read(l.db.QueryRowContext(ctx,
		"SELECT seq,payload FROM notifications WHERE seq=? AND event_id=? AND at_ns>?",
		n.Seq, n.EventID, l.now().Add(-l.limits.MaxAge).UnixNano()))
	if err != nil {
		return err
	}
	if d.Guard == nil || d.Send == nil {
		return ErrOffline
	}
	permit, ok := d.Guard.Permit()
	if !ok || permit.Err() != nil {
		return ErrOffline
	}
	sendCtx, cancel := context.WithCancel(permit)
	defer cancel()
	stop := context.AfterFunc(ctx, cancel)
	defer stop()
	if err := ctx.Err(); err != nil {
		return err
	}
	if err := l.closeCtx.Err(); err != nil {
		return err
	}
	// The desktop may have handled an approval after CatchUp returned.
	pending := current(sendCtx, stored, d.CheckApproval)
	if err := sendCtx.Err(); err != nil {
		return err
	}
	if !pending || !unexpired(stored, l.now()) {
		return ErrStale
	}
	// Cancellation forwarding via AfterFunc can lag behind a slow check
	// returning. Consult both sources directly before invoking the sink.
	if err := ctx.Err(); err != nil {
		return err
	}
	if err := l.closeCtx.Err(); err != nil {
		return err
	}
	return d.Send(sendCtx, stored)
}
