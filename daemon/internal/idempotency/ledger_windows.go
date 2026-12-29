package idempotency

import (
	"bytes"
	"context"
	"database/sql"
	"errors"
	"sync"
	"time"

	"pane/daemon/internal/crypto"
	"pane/daemon/internal/store"
)

const schema = `
CREATE TABLE IF NOT EXISTS operations (
 device_id TEXT NOT NULL, idempotency_key TEXT NOT NULL, binding BLOB NOT NULL,
 state TEXT NOT NULL CHECK (state IN ('pending','succeeded','failed','uncertain','expired')),
 PRIMARY KEY(device_id,idempotency_key)
) STRICT;
CREATE TABLE IF NOT EXISTS receipt_scopes (
 device_id TEXT NOT NULL, idempotency_key TEXT NOT NULL, scope BLOB NOT NULL,
 PRIMARY KEY(device_id,idempotency_key),
 FOREIGN KEY(device_id,idempotency_key) REFERENCES operations(device_id,idempotency_key)
) STRICT;
CREATE TABLE IF NOT EXISTS scoped_results (
 device_id TEXT NOT NULL, idempotency_key TEXT NOT NULL, response BLOB NOT NULL,
 PRIMARY KEY(device_id,idempotency_key),
 FOREIGN KEY(device_id,idempotency_key) REFERENCES receipt_scopes(device_id,idempotency_key)
) STRICT;
CREATE TABLE IF NOT EXISTS agent_receipts (
 device_id TEXT NOT NULL, idempotency_key TEXT NOT NULL, response BLOB NOT NULL,
 PRIMARY KEY(device_id,idempotency_key),
 FOREIGN KEY(device_id,idempotency_key) REFERENCES operations(device_id,idempotency_key)
) STRICT;
CREATE TABLE IF NOT EXISTS approval_claims (
 agent_instance TEXT NOT NULL, session_id TEXT NOT NULL, turn_id TEXT NOT NULL,
 approval_id TEXT NOT NULL, version INTEGER NOT NULL, expires_at TEXT NOT NULL,
 device_id TEXT NOT NULL, idempotency_key TEXT NOT NULL,
 PRIMARY KEY(agent_instance,session_id,turn_id,approval_id,version),
 FOREIGN KEY(device_id,idempotency_key) REFERENCES operations(device_id,idempotency_key)
) STRICT;
UPDATE operations SET state='uncertain' WHERE state='pending';
`

type Ledger struct {
	db           *sql.DB
	closeDB      func() error
	now          func() time.Time
	lifecycle    sync.RWMutex
	legacyExpiry bool
}

func Open(path string) (*Ledger, error) {
	db, closeDB, err := store.OpenLedgerDB(path)
	if err != nil {
		return nil, err
	}
	legacyExpiry, err := migrate(db)
	if err != nil {
		closeDB()
		return nil, err
	}
	return &Ledger{db: db, legacyExpiry: legacyExpiry, closeDB: sync.OnceValue(closeDB), now: time.Now}, nil
}

var ErrCapacity = errors.New("device ledger capacity reached")

const maxDeviceKeys = 100000

// Round up so compaction cannot erase a live receipt. Milliseconds cover even
// the largest wire TTL without overflowing int64 or time.Duration.
func expiryMillis(t time.Time) int64 {
	ms := t.UnixMilli()
	if t.Nanosecond()%1_000_000 != 0 {
		ms++
	}
	return ms
}

func migrate(db *sql.DB) (bool, error) {
	tx, err := db.Begin()
	if err != nil {
		return false, err
	}
	defer tx.Rollback()
	if _, err = tx.Exec(schema); err != nil {
		return false, err
	}
	var indexed, legacy bool
	if err = tx.QueryRow(`SELECT max(name='expires_at_unix_ms'),max(name='expires_at') FROM pragma_table_info('operations')`).Scan(&indexed, &legacy); err != nil {
		return false, err
	}
	if !indexed {
		if _, err = tx.Exec("ALTER TABLE operations ADD COLUMN expires_at_unix_ms INTEGER"); err != nil {
			return false, err
		}
		if err = backfillExpiry(tx, legacy); err != nil {
			return false, err
		}
	}
	_, err = tx.Exec(`
        CREATE INDEX IF NOT EXISTS operations_expiry ON operations(expires_at_unix_ms)
          WHERE state IN ('succeeded','failed');
        CREATE TABLE IF NOT EXISTS device_usage (device_id TEXT PRIMARY KEY, keys_used INTEGER NOT NULL) STRICT;
        CREATE TRIGGER IF NOT EXISTS compact_receipts AFTER UPDATE OF state ON operations
        WHEN NEW.state='expired' BEGIN
          DELETE FROM scoped_results WHERE device_id=NEW.device_id AND idempotency_key=NEW.idempotency_key;
          DELETE FROM receipt_scopes WHERE device_id=NEW.device_id AND idempotency_key=NEW.idempotency_key;
          DELETE FROM agent_receipts WHERE device_id=NEW.device_id AND idempotency_key=NEW.idempotency_key;
        END;
    `)
	if err != nil {
		return false, err
	}
	if !indexed {
		if _, err = tx.Exec(`INSERT INTO device_usage SELECT device_id,count(*) FROM operations GROUP BY device_id;
            UPDATE operations SET state='expired',binding=x'' WHERE state='expired';`); err != nil {
			return false, err
		}
	}
	return legacy, tx.Commit()
}

// Original databases stored issuedAt and ttlSeconds in the canonical binding.
// Also accept schemas with a separate RFC3339 deadline. Fail closed on damage.
func backfillExpiry(tx *sql.Tx, legacy bool) error {
	source := "binding"
	if legacy {
		source = "expires_at"
	}
	rows, err := tx.Query("SELECT rowid," + source + " FROM operations WHERE state!='expired' ORDER BY rowid")
	if err != nil {
		return err
	}
	defer rows.Close()
	for rows.Next() {
		var id int64
		var raw []byte
		if err := rows.Scan(&id, &raw); err != nil {
			return err
		}
		var deadline time.Time
		if legacy {
			deadline, err = time.Parse(time.RFC3339Nano, string(raw))
			if err != nil {
				return err
			}
		} else {
			b, err := crypto.DecodeWire[Binding](raw)
			if err != nil || b.Validate() != nil {
				return crypto.ErrWire
			}
			deadline = b.expiry()
		}
		if _, err = tx.Exec("UPDATE operations SET expires_at_unix_ms=? WHERE rowid=?", expiryMillis(deadline), id); err != nil {
			return err
		}
	}
	return rows.Err()
}

// CompactExpired retains the primary key and every approval claim forever.
// The trigger clears dependent payloads in the same atomic write. Freed SQLite
// pages are reusable without blocking the daemon on a whole-database VACUUM.
func (l *Ledger) CompactExpired(now time.Time, batch int) (int, error) {
	if batch <= 0 {
		return 0, nil
	}
	l.lifecycle.RLock()
	defer l.lifecycle.RUnlock()
	result, err := l.db.Exec(`UPDATE operations SET state='expired',binding=x'',expires_at_unix_ms=NULL
        WHERE rowid IN (SELECT rowid FROM operations WHERE state IN ('succeeded','failed')
        AND expires_at_unix_ms<=? ORDER BY expires_at_unix_ms LIMIT ?)`, now.UnixMilli(), min(batch, 1024))
	if err != nil {
		return 0, err
	}
	n, err := result.RowsAffected()
	return int(n), err
}

func (l *Ledger) Close() error {
	l.lifecycle.Lock()
	defer l.lifecycle.Unlock()
	return l.closeDB()
}

type queryer interface {
	QueryRowContext(context.Context, string, ...any) *sql.Row
}

func read(ctx context.Context, db queryer, q Lookup) (Record, error) {
	var raw []byte
	var state State
	err := db.QueryRowContext(ctx, "SELECT binding,state FROM operations WHERE device_id=? AND idempotency_key=?", q.DeviceID, q.IdempotencyKey).Scan(&raw, &state)
	if err != nil {
		return Record{}, err
	}
	if state == "expired" {
		return Record{}, q.reject("expired")
	}
	b, err := crypto.DecodeWire[Binding](raw)
	if err != nil || b.Validate() != nil || b.Lookup() != q {
		return Record{}, crypto.ErrWire
	}
	return Record{"record", b, state}, nil
}

// Lookup enforces the original deadline, even if a retry supplied a later one.
func (l *Ledger) Lookup(ctx context.Context, device string, q Lookup) (Record, error) {
	if err := q.check(device); err != nil {
		return Record{}, err
	}
	r, err := read(ctx, l.db, q)
	if err == nil && r.Binding.expired(l.now()) {
		return Record{}, q.reject("expired")
	}
	return r, err
}

// Authority must re-query the live agent and check fresh user verification
// for this exact decision. Adapters without conditional submission must stay
// read-only. All local claimants (including desktop) use this same ledger.
type Authority func(context.Context, ApprovalTarget) (live ApprovalTarget, pending, userVerified bool, err error)

// Effect returns Failed only for definitive failures. An ambiguous submit,
// including timeout after dispatch, must return Uncertain.
type Effect func(context.Context) (State, error)

func (l *Ledger) Execute(ctx context.Context, device string, b Binding, body Body, authority Authority, effect Effect) (Record, error) {
	return l.execute(ctx, device, b, body, nil, authority, effect, nil)
}

// ExecuteScoped commits server-derived authorization metadata in the same
// transaction as the reservation, before the effect can be dispatched.
func (l *Ledger) ExecuteScoped(ctx context.Context, device string, b Binding, body Body, scope []byte, effect Effect) (Record, error) {
	if len(scope) == 0 || b.ApprovalRef != nil {
		return Record{}, crypto.ErrWire
	}
	return l.execute(ctx, device, b, body, scope, nil, effect, nil)
}

// ExecuteScopedResult saves the server's actual publication result atomically
// with success. The original scope remains immutable for retries.
func (l *Ledger) ExecuteScopedResult(ctx context.Context, device string, b Binding, body Body, scope []byte, effect func(context.Context) (State, []byte, error)) (Record, error) {
	if len(scope) == 0 || b.ApprovalRef != nil || effect == nil {
		return Record{}, crypto.ErrWire
	}
	var response []byte
	return l.execute(ctx, device, b, body, scope, nil, func(ctx context.Context) (State, error) {
		state, data, err := effect(ctx)
		if state == Succeeded && (err != nil || len(data) == 0) {
			return Uncertain, errors.Join(ErrUnproven, err)
		}
		response = data
		return state, err
	}, &response)
}

// ReplayScopedResult returns stored bytes only after the same authorization
// and binding checks used by a commit retry. It never reserves a key.
func (l *Ledger) ReplayScopedResult(ctx context.Context, device string, b Binding, authorize func([]byte) (Body, error)) (Record, []byte, bool, error) {
	r, found, err := l.ReplayScoped(ctx, device, b, authorize)
	if err != nil || !found || r.State != Succeeded {
		return r, nil, found, err
	}
	var response []byte
	err = l.db.QueryRowContext(ctx, "SELECT response FROM scoped_results WHERE device_id=? AND idempotency_key=?", device, b.IdempotencyKey).Scan(&response)
	if errors.Is(err, sql.ErrNoRows) {
		err = ErrUnproven
	}
	return r, response, true, err
}

// ExecuteAgent uses the same reservations and approval claims as Execute.
// The non-enveloped agent API needs its original response on replay, even
// when the CLI and its live session are gone. Never re-run a missing receipt.
func (l *Ledger) ExecuteAgent(ctx context.Context, device string, b Binding, body Body, authority Authority, effect func() ([]byte, error)) ([]byte, error) {
	if effect == nil {
		return nil, crypto.ErrWire
	}
	var response []byte
	r, err := l.execute(ctx, device, b, body, nil, authority, func(context.Context) (State, error) {
		var err error
		response, err = effect()
		if err != nil || len(response) == 0 {
			return Uncertain, err
		}
		return Succeeded, nil
	}, &response)
	if err != nil {
		return nil, err
	}
	if r.State != Succeeded {
		return nil, ErrUnproven
	}
	if response == nil {
		err = l.db.QueryRowContext(ctx, "SELECT response FROM agent_receipts WHERE device_id=? AND idempotency_key=?", device, b.IdempotencyKey).Scan(&response)
		if errors.Is(err, sql.ErrNoRows) {
			return nil, ErrUnproven
		}
	}
	return response, err
}

func (l *Ledger) execute(ctx context.Context, device string, b Binding, body Body, scope []byte, authority Authority, effect Effect, response *[]byte) (Record, error) {
	if err := b.Lookup().check(device); err != nil {
		return Record{}, err
	}
	if b.Validate() != nil || effect == nil {
		return Record{}, crypto.ErrWire
	}
	if b.ApprovalRef != nil {
		a := *b.ApprovalRef
		b.ApprovalRef = &a
		if body.Target != a {
			return Record{}, b.Lookup().reject("idempotency_conflict")
		}
	}
	digest, err := body.Digest(b.OpType)
	if err != nil || digest != b.PayloadDigest {
		return Record{}, b.Lookup().reject("idempotency_conflict")
	}
	l.lifecycle.RLock()
	defer l.lifecycle.RUnlock()
	r, fresh, err := l.reserve(ctx, b, scope, authority)
	if !fresh || err != nil {
		return r, err
	}

	// Independent of the caller's lifetime. Even if it disconnects we
	// must try to save the outcome. A panic leaves a durable reservation.
	// A durable commit can itself outlast either deadline. Only this
	// pre-dispatch path knows for certain that nothing was submitted.
	now := l.now()
	switch {
	case b.expired(now):
		return Record{}, l.unsent(b.Lookup(), "expired", b.Lookup().reject("expired"))
	case b.ApprovalRef.expired(now):
		return Record{}, l.unsent(b.Lookup(), Failed, b.Lookup().reject("stale_approval"))
	case ctx.Err() != nil:
		return Record{}, l.unsent(b.Lookup(), Failed, ctx.Err())
	}
	state, err := effect(ctx)
	if state != Succeeded && state != Failed {
		state = Uncertain
		if err == nil {
			err = ErrUnproven
		}
	}
	if response != nil && state == Succeeded {
		return l.commitResult(r, *response, scope != nil)
	}
	result, saveErr := l.transition(r, state)
	return result, errors.Join(err, saveErr)
}

// Retire an unsent reservation and release its claim in one transaction.
// Once effect has been called no code path may release a claim this way.
func settleUnsent(tx *sql.Tx, q Lookup, state State) error {
	result, err := tx.Exec("UPDATE operations SET state=?, binding=CASE WHEN ?='expired' THEN x'' ELSE binding END WHERE device_id=? AND idempotency_key=? AND state='pending'", state, state, q.DeviceID, q.IdempotencyKey)
	if err != nil {
		return err
	}
	if n, err := result.RowsAffected(); err != nil || n != 1 {
		return ErrUnproven
	}
	if _, err = tx.Exec("DELETE FROM approval_claims WHERE device_id=? AND idempotency_key=?", q.DeviceID, q.IdempotencyKey); err != nil {
		return err
	}
	return tx.Commit()
}

func (l *Ledger) unsent(q Lookup, state State, reason error) error {
	tx, err := l.db.Begin()
	if err == nil {
		defer tx.Rollback()
		err = settleUnsent(tx, q, state)
	}
	if err != nil {
		return errors.Join(reason, err)
	}
	return reason
}

func checkRetry(old, b Binding, now time.Time) error {
	if old.expired(now) || b.expired(now) {
		return b.Lookup().reject("expired")
	}
	if old.OpType != b.OpType || old.PayloadDigest != b.PayloadDigest ||
		(b.ApprovalRef != nil && *old.ApprovalRef != *b.ApprovalRef) {
		return b.Lookup().reject("idempotency_conflict")
	}
	return nil
}

func readScope(ctx context.Context, db queryer, q Lookup) ([]byte, error) {
	var raw []byte
	err := db.QueryRowContext(ctx, "SELECT scope FROM receipt_scopes WHERE device_id=? AND idempotency_key=?", q.DeviceID, q.IdempotencyKey).Scan(&raw)
	if errors.Is(err, sql.ErrNoRows) {
		// A legacy reservation without an authorization scope never permits
		// a new effect or disclosure of its outcome.
		err = q.reject("idempotency_conflict")
	}
	return raw, err
}

// ReplayScoped never dispatches an effect. Only a missing reservation permits
// the caller to proceed to fresh authorization and ExecuteScoped. Rebuild the
// effective body using both the actual retry and the saved authorization scope.
func (l *Ledger) ReplayScoped(ctx context.Context, device string, b Binding, authorize func([]byte) (Body, error)) (Record, bool, error) {
	if b.Validate() != nil || b.ApprovalRef != nil {
		return Record{}, false, crypto.ErrWire
	}
	r, err := l.Lookup(ctx, device, b.Lookup())
	if errors.Is(err, sql.ErrNoRows) {
		return Record{}, false, nil
	}
	if err != nil {
		return Record{}, false, err
	}
	if err = checkRetry(r.Binding, b, l.now()); err != nil {
		return Record{}, false, err
	}
	scope, err := readScope(ctx, l.db, b.Lookup())
	if err != nil {
		return Record{}, false, err
	}
	body, err := authorize(scope)
	if err != nil {
		return Record{}, false, err
	}
	if digest, err := body.Digest(b.OpType); err != nil || digest != b.PayloadDigest {
		return Record{}, false, b.Lookup().reject("idempotency_conflict")
	}
	if err = checkRetry(r.Binding, b, l.now()); err != nil {
		return Record{}, false, err
	}
	return r, true, nil
}

func (l *Ledger) reserve(ctx context.Context, b Binding, scope []byte, authority Authority) (Record, bool, error) {
	q := b.Lookup()
	tx, err := l.db.BeginTx(ctx, nil)
	if err != nil {
		return Record{}, false, err
	}
	defer tx.Rollback()
	r, err := read(ctx, tx, q)
	now := l.now()
	if err == nil {
		if err := checkRetry(r.Binding, b, now); err != nil {
			return Record{}, false, err
		}
		if scope != nil {
			prior, err := readScope(ctx, tx, q)
			if err != nil {
				return Record{}, false, err
			}
			if !bytes.Equal(scope, prior) {
				return Record{}, false, q.reject("idempotency_conflict")
			}
		}
		return r, false, nil
	}
	if !errors.Is(err, sql.ErrNoRows) {
		return Record{}, false, err
	}
	raw, err := crypto.Canonical(b)
	if err != nil {
		return Record{}, false, err
	}
	state := Pending
	if b.expired(now) {
		state = "expired"
	} // tombstone even on first sight
	// Charge only a new reservation, in the same transaction. Existing keys
	// remain replayable even when a device reaches the lifetime limit.
	usage, err := tx.ExecContext(ctx, `INSERT INTO device_usage VALUES(?,1) ON CONFLICT(device_id)
        DO UPDATE SET keys_used=keys_used+1 WHERE keys_used<?`, q.DeviceID, maxDeviceKeys)
	if err != nil {
		return Record{}, false, err
	}
	if n, err := usage.RowsAffected(); err != nil || n != 1 {
		if err != nil {
			return Record{}, false, err
		}
		return Record{}, false, ErrCapacity
	}
	if state == "expired" {
		raw = []byte{}
	}
	columns := "device_id,idempotency_key,binding,state,expires_at_unix_ms"
	values := "?,?,?,?,?"
	args := []any{q.DeviceID, q.IdempotencyKey, raw, state, expiryMillis(b.expiry())}
	if l.legacyExpiry {
		columns += ",expires_at"
		values += ",?"
		args = append(args, b.expiry().UTC().Format(time.RFC3339Nano))
	}
	if _, err = tx.ExecContext(ctx, "INSERT INTO operations ("+columns+") VALUES("+values+")", args...); err != nil {
		return Record{}, false, err
	}
	if state == "expired" {
		if err = tx.Commit(); err != nil {
			return Record{}, false, err
		}
		return Record{}, false, q.reject("expired")
	}
	if scope != nil {
		if _, err = tx.ExecContext(ctx, "INSERT INTO receipt_scopes VALUES(?,?,?)", q.DeviceID, q.IdempotencyKey, scope); err != nil {
			return Record{}, false, err
		}
	}
	if a := b.ApprovalRef; a != nil {
		if err = l.claim(ctx, tx, q, *a, authority); err != nil {
			return Record{}, false, err
		}
	}
	now = l.now()
	if b.expired(now) {
		// A slow authoritative query must not make the expired key reusable,
		// or strand a claim that was never eligible for dispatch.
		if err = settleUnsent(tx, q, "expired"); err != nil {
			return Record{}, false, err
		}
		return Record{}, false, q.reject("expired")
	}
	if b.ApprovalRef.expired(now) {
		return Record{}, false, q.reject("stale_approval")
	}
	if err = tx.Commit(); err != nil {
		return Record{}, false, err
	}
	return Record{"record", b, Pending}, true, nil
}

func (l *Ledger) claim(ctx context.Context, tx *sql.Tx, q Lookup, a ApprovalTarget, authority Authority) error {
	if authority == nil || a.expired(l.now()) {
		return q.reject("stale_approval")
	}
	// Check prior ownership first so a concurrent loser observes already_claimed
	// even if the winner has since resolved the external approval.
	var held int
	err := tx.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM approval_claims WHERE
        agent_instance=? AND session_id=? AND turn_id=? AND approval_id=? AND version=?)`,
		a.AgentInstance, a.SessionID, a.TurnID, a.ApprovalID, a.Version).Scan(&held)
	if err != nil {
		return err
	}
	if held != 0 {
		return q.reject("already_claimed")
	}
	live, pending, verified, err := authority(ctx, a)
	if err != nil || !verified || !pending || live != a || a.expired(l.now()) {
		return q.reject("stale_approval")
	}
	_, err = tx.ExecContext(ctx, "INSERT INTO approval_claims VALUES(?,?,?,?,?,?,?,?)",
		a.AgentInstance, a.SessionID, a.TurnID, a.ApprovalID, a.Version, a.ExpiresAt, q.DeviceID, q.IdempotencyKey)
	return err
}

func (l *Ledger) transition(r Record, to State) (Record, error) {
	return transition(l.db, r, to)
}

// Commit result and state together independently of the HTTP context. A
// failed commit leaves a pending reservation for startup recovery.
func (l *Ledger) commitResult(r Record, response []byte, scoped bool) (Record, error) {
	tx, err := l.db.Begin()
	if err != nil {
		return r, err
	}
	defer tx.Rollback()
	query := "INSERT INTO agent_receipts VALUES(?,?,?)"
	if scoped {
		query = "INSERT INTO scoped_results VALUES(?,?,?)"
	}
	if _, err = tx.Exec(query, r.Binding.DeviceID, r.Binding.IdempotencyKey, response); err != nil {
		return r, err
	}
	result, err := transition(tx, r, Succeeded)
	if err != nil {
		return r, err
	}
	return result, tx.Commit()
}

func transition(db interface {
	Exec(string, ...any) (sql.Result, error)
}, r Record, to State) (Record, error) {
	res, err := db.Exec(`UPDATE operations SET state=? WHERE device_id=? AND idempotency_key=? AND state=?`,
		to, r.Binding.DeviceID, r.Binding.IdempotencyKey, r.State)
	if err != nil {
		return r, err
	}
	n, err := res.RowsAffected()
	if err != nil || n != 1 {
		return r, ErrUnproven
	}
	r.State = to
	return r, nil
}

// Reconcile may only record a proven terminal outcome. It never calls Effect.
func (l *Ledger) Reconcile(ctx context.Context, device string, q Lookup, proof func(context.Context, Record) (State, bool, error)) (Record, error) {
	l.lifecycle.RLock()
	defer l.lifecycle.RUnlock()
	// An authoritative reconciliation can still resolve an old result.
	// It never grants a fresh dispatch or extends the key's lifetime.
	if err := q.check(device); err != nil {
		return Record{}, err
	}
	r, err := read(ctx, l.db, q)
	if err != nil || r.State != Uncertain {
		return r, err
	}
	if proof == nil {
		return r, ErrUnproven
	}
	state, proven, err := proof(ctx, r)
	if err != nil || !proven || (state != Succeeded && state != Failed) {
		return r, ErrUnproven
	}
	return l.transition(r, state)
}
