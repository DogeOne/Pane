package idempotency

import (
	"bytes"
	"context"
	"path/filepath"
	"testing"
	"time"

	"pane/daemon/internal/crypto"
	"pane/daemon/internal/store"
)

func TestCompactExpired(t *testing.T) {
	path := filepath.Join(t.TempDir(), "ledger.db")
	l := open(t, path)
	b := binding("send_message", message)
	big := bytes.Repeat([]byte("x"), 64<<10)
	for _, state := range []State{Succeeded, Failed, Uncertain, Pending} {
		b.IdempotencyKey = string(state)
		if state == Pending {
			if _, fresh, err := l.reserve(t.Context(), b, big, nil); err != nil || !fresh {
				t.Fatal(err)
			}
			continue
		}
		_, err := l.ExecuteScopedResult(t.Context(), b.DeviceID, b, message, big, func(context.Context) (State, []byte, error) { return state, big, nil })
		if state != Uncertain && err != nil {
			t.Fatal(err)
		}
	}
	b.IdempotencyKey = "agent"
	if _, err := l.ExecuteAgent(t.Context(), b.DeviceID, b, message, nil, func() ([]byte, error) { return big, nil }); err != nil {
		t.Fatal(err)
	}
	size := func() int {
		var n int
		err := l.db.QueryRow(`SELECT (SELECT total(length(binding)) FROM operations)
          +(SELECT total(length(response)) FROM agent_receipts)
          +(SELECT total(length(response)) FROM scoped_results)
          +(SELECT total(length(scope)) FROM receipt_scopes)`).Scan(&n)
		if err != nil {
			t.Fatal(err)
		}
		return n
	}
	before := size()
	compact := func(at time.Time, batch, want int) {
		t.Helper()
		if n, err := l.CompactExpired(at, batch); err != nil || n != want {
			t.Fatal(n, err)
		}
	}
	compact(instant.Add(time.Minute-time.Nanosecond), 100, 0)
	later := instant.Add(2 * time.Minute)
	compact(later, 1, 1)
	compact(later, 100, 2)
	compact(later, 100, 0)
	if after := size(); after > before-4*len(big) {
		t.Fatal(before, after)
	}
	for _, state := range []State{Pending, Uncertain} {
		b.IdempotencyKey = string(state)
		r, err := read(t.Context(), l.db, b.Lookup())
		if err != nil || r.State != state || r.Binding != b {
			t.Fatal(r, err)
		}
		saved, err := readScope(t.Context(), l.db, b.Lookup())
		if err != nil || !bytes.Equal(saved, big) {
			t.Fatal(err)
		}
	}
	if err := l.Close(); err != nil {
		t.Fatal(err)
	}
	l = open(t, path)
	b.TTLSeconds = crypto.MaxSafeInteger
	for _, key := range []string{"agent", "succeeded", "failed"} {
		b.IdempotencyKey = key
		_, err := l.Execute(t.Context(), b.DeviceID, b, message, nil, never)
		rejected(t, err, "expired")
		_, err = l.Lookup(t.Context(), b.DeviceID, b.Lookup())
		rejected(t, err, "expired")
	}
}

func TestMigrateExpiryAndDeviceLimit(t *testing.T) {
	for _, legacy := range []bool{false, true} {
		path := filepath.Join(t.TempDir(), "old.db")
		db, closeDB, err := store.OpenLedgerDB(path)
		if err != nil {
			t.Fatal(err)
		}
		if _, err = db.Exec(schema); err != nil {
			t.Fatal(err)
		}
		if legacy {
			if _, err = db.Exec("ALTER TABLE operations ADD COLUMN expires_at TEXT"); err != nil {
				t.Fatal(err)
			}
		}
		b := binding("send_message", message)
		for _, key := range []string{"one", "two", "three"} {
			b.IdempotencyKey = key
			raw, err := crypto.Canonical(b)
			if err != nil {
				t.Fatal(err)
			}
			if legacy {
				_, err = db.Exec("INSERT INTO operations VALUES(?,?,?,'succeeded',?)", b.DeviceID, key, raw, b.expiry().UTC().Format(time.RFC3339Nano))
			} else {
				_, err = db.Exec("INSERT INTO operations VALUES(?,?,?,'succeeded')", b.DeviceID, key, raw)
			}
			if err != nil {
				t.Fatal(err)
			}
		}
		if err := closeDB(); err != nil {
			t.Fatal(err)
		}
		l := open(t, path)
		if n, err := l.CompactExpired(instant.Add(time.Hour), 4); err != nil || n != 3 {
			t.Fatal(n, err)
		}
		if _, err = l.db.Exec("UPDATE device_usage SET keys_used=?", maxDeviceKeys); err != nil {
			t.Fatal(err)
		}
		_, err = l.Execute(t.Context(), b.DeviceID, b, message, nil, never)
		rejected(t, err, "expired")
		b.IdempotencyKey = "new"
		if _, err = l.Execute(t.Context(), b.DeviceID, b, message, nil, never); err != ErrCapacity {
			t.Fatal(err)
		}
		b.DeviceID = "other"
		b.TTLSeconds = crypto.MaxSafeInteger
		if _, err = l.Execute(t.Context(), b.DeviceID, b, message, nil, func(context.Context) (State, error) { return Succeeded, nil }); err != nil {
			t.Fatal(err)
		}
		if n, err := l.CompactExpired(instant.Add(time.Hour), 4); err != nil || n != 0 {
			t.Fatal(n, err)
		}
	}
}
