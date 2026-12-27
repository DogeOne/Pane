package events

import (
	"container/list"
	"context"
	"database/sql"
	"encoding/json/v2"
	"errors"
	"sync"
	"time"

	"pane/daemon/internal/crypto"
	"pane/daemon/internal/store"
)

// A database belongs to one paired device for its whole lifetime. Retention
// removes a prefix, so the next retained sequence is durable even if no rows
// survive. Never derive the next sequence from the remaining events.
const schema = `
CREATE TABLE IF NOT EXISTS event_cursor (
 singleton INTEGER PRIMARY KEY CHECK (singleton=1),
 device_id TEXT NOT NULL,
 latest_seq INTEGER NOT NULL CHECK (latest_seq BETWEEN 0 AND 9007199254740991),
 pruned_through_seq INTEGER NOT NULL CHECK (pruned_through_seq BETWEEN 0 AND latest_seq),
 oldest_retained_seq INTEGER GENERATED ALWAYS AS
   (CASE WHEN latest_seq>pruned_through_seq THEN pruned_through_seq+1 END) STORED
) STRICT;
CREATE TABLE IF NOT EXISTS notifications (
 seq INTEGER PRIMARY KEY CHECK (seq BETWEEN 1 AND 9007199254740991),
 at_ns INTEGER NOT NULL,
 payload TEXT NOT NULL CHECK (
   json_valid(payload) AND json_extract(payload,'$.seq') IS seq AND
   json_extract(payload,'$.delivery') IS 'direct_only' AND
   json_type(payload,'$.thirdPartyPush') IS 'false' AND
   json_type(payload,'$.signalingRelay') IS 'false'
 ),
 dedupe_key TEXT AS (json_extract(payload,'$.dedupeKey')) NOT NULL UNIQUE,
 event_id TEXT AS (json_extract(payload,'$.eventId')) NOT NULL UNIQUE
) STRICT;
CREATE INDEX IF NOT EXISTS event_time ON notifications(at_ns);
`

type Retention struct {
	MaxAge   time.Duration
	MaxCount int64
}

type Ledger struct {
	db      *sql.DB
	closeDB func() error
	device  string
	limits  Retention
	now     func() time.Time

	liveMu sync.Mutex // orders PublishDirect commits and their queue entries
	live   list.List

	deliveryMu  sync.Mutex // serializes admission with cancellation at Close
	deliveries  sync.WaitGroup
	closeCtx    context.Context
	closeCancel context.CancelFunc
}

var (
	ErrDeviceMismatch = errors.New("event ledger device mismatch")
	ErrConflict       = errors.New("event dedupe key already bound to another payload")
)

func Open(path, device string, limits Retention) (*Ledger, error) {
	return openLedger(path, device, limits, time.Now)
}

func openLedger(path, device string, limits Retention, now func() time.Time) (*Ledger, error) {
	if !crypto.ValidID(device) || limits.MaxAge <= 0 || limits.MaxCount <= 0 || limits.MaxCount > crypto.MaxSafeInteger {
		return nil, crypto.ErrWire
	}
	db, closeDB, err := store.OpenLedgerDB(path)
	if err != nil {
		return nil, err
	}
	if _, err = db.Exec(schema); err != nil {
		closeDB()
		return nil, err
	}
	if _, err = db.Exec("INSERT OR IGNORE INTO event_cursor(singleton,device_id,latest_seq,pruned_through_seq) VALUES (1,?,0,0)", device); err != nil {
		closeDB()
		return nil, err
	}
	var owner string
	if err = db.QueryRow("SELECT device_id FROM event_cursor WHERE singleton=1").Scan(&owner); err != nil || owner != device {
		closeDB()
		return nil, ErrDeviceMismatch
	}
	l := &Ledger{db: db, closeDB: sync.OnceValue(closeDB), device: device, limits: limits, now: now}
	l.closeCtx, l.closeCancel = context.WithCancel(context.Background())
	// A restart may tighten either bound. Enforce both before replay can
	// observe any retained row, even when no catch-up request follows.
	if err := l.Prune(context.Background()); err != nil {
		l.Close()
		return nil, err
	}
	return l, nil
}

// Close keeps the exclusive opener lock until all delivery callbacks return,
// including those that ignore cancellation. Call it outside those callbacks.
func (l *Ledger) Close() error {
	l.deliveryMu.Lock()
	l.closeCancel()
	l.deliveryMu.Unlock()
	l.deliveries.Wait()
	return l.closeDB()
}

func (l *Ledger) admitDelivery(ctx context.Context, device string) (context.Context, func(), error) {
	if device != "" && device != l.device {
		return nil, nil, ErrDeviceMismatch
	}
	l.deliveryMu.Lock()
	defer l.deliveryMu.Unlock()
	// The canceled lifetime is the closing flag. No Add can follow the
	// transition to closing, even if several callers concurrently Close.
	if err := l.closeCtx.Err(); err != nil {
		return nil, nil, err
	}
	l.deliveries.Add(1)
	ctx, cancel := context.WithCancel(ctx)
	stop := context.AfterFunc(l.closeCtx, cancel)
	return ctx, func() {
		stop()
		cancel()
		l.deliveries.Done()
	}, nil
}

type cursor struct {
	latest, pruned int64
}

// Always remove a prefix, including across wall clock changes. Advancing
// the watermark and deleting rows commit together. An empty log still
// remembers all sequences it has issued.
func (l *Ledger) prune(ctx context.Context, tx *sql.Tx, now time.Time) (cursor, error) {
	var c cursor
	err := tx.QueryRowContext(ctx, `UPDATE event_cursor SET pruned_through_seq=max(
        pruned_through_seq, latest_seq-?,
        coalesce((SELECT max(seq) FROM notifications WHERE at_ns<=?),0))
        WHERE singleton=1 RETURNING latest_seq,pruned_through_seq`,
		l.limits.MaxCount, now.Add(-l.limits.MaxAge).UnixNano()).Scan(&c.latest, &c.pruned)
	if err == nil && c.pruned > 0 {
		_, err = tx.ExecContext(ctx, "DELETE FROM notifications WHERE seq<=?", c.pruned)
	}
	return c, err
}

// Prune also permits housekeeping while a device is idle. Publish and
// CatchUp enforce both bounds themselves before exposing any records.
func (l *Ledger) Prune(ctx context.Context) error {
	tx, err := l.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	if _, err = l.prune(ctx, tx, l.now()); err != nil {
		return err
	}
	return tx.Commit()
}

type scanner interface{ Scan(...any) error }

func read(row scanner) (Notification, error) {
	var seq int64
	var raw []byte
	if err := row.Scan(&seq, &raw); err != nil {
		return Notification{}, err
	}
	var n Notification
	if json.Unmarshal(raw, &n) != nil || n.Seq != seq {
		return Notification{}, crypto.ErrWire
	}
	return n, nil
}

func sameEvent(a, b Event) bool {
	if a.ApprovalRef != nil && b.ApprovalRef != nil {
		if *a.ApprovalRef != *b.ApprovalRef {
			return false
		}
		a.ApprovalRef, b.ApprovalRef = nil, nil
	}
	return a == b
}

// Publish returns fresh=true only after committing the first occurrence.
// A retained key is an idempotent retry only for the same source payload.
func (l *Ledger) Publish(ctx context.Context, e Event) (Notification, bool, error) {
	var zero Notification
	if e.ApprovalRef != nil {
		ref := *e.ApprovalRef
		e.ApprovalRef = &ref
	}
	if !e.valid() {
		return zero, false, crypto.ErrWire
	}
	tx, err := l.db.BeginTx(ctx, nil)
	if err != nil {
		return zero, false, err
	}
	defer tx.Rollback()
	now := l.now().UTC()
	c, err := l.prune(ctx, tx, now)
	if err != nil {
		return zero, false, err
	}
	old, err := read(tx.QueryRowContext(ctx, "SELECT seq,payload FROM notifications WHERE dedupe_key=?", e.DedupeKey))
	if err == nil {
		if !sameEvent(old.Event, e) {
			return zero, false, ErrConflict
		}
		return old, false, tx.Commit()
	}
	if !errors.Is(err, sql.ErrNoRows) {
		return zero, false, err
	}
	if c.latest == crypto.MaxSafeInteger {
		return zero, false, errors.New("event sequence exhausted")
	}
	n := Notification{Kind: "notification", Seq: c.latest + 1, EventID: crypto.Nonce(), OccurredAt: now.Format(time.RFC3339Nano), Event: e}
	raw, err := json.Marshal(n)
	if err != nil {
		return zero, false, err
	}
	if _, err = tx.ExecContext(ctx, "INSERT INTO notifications(seq,at_ns,payload) VALUES(?,?,?)", n.Seq, now.UnixNano(), string(raw)); err != nil {
		return zero, false, err
	}
	if _, err = tx.ExecContext(ctx, "UPDATE event_cursor SET latest_seq=? WHERE singleton=1", n.Seq); err != nil {
		return zero, false, err
	}
	if n.Seq-c.pruned > l.limits.MaxCount {
		if _, err = l.prune(ctx, tx, now); err != nil {
			return zero, false, err
		}
	}
	if err = tx.Commit(); err != nil {
		return zero, false, err
	}
	return n, true, nil
}
