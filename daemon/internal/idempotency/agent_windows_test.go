package idempotency

import (
	"context"
	"errors"
	"path/filepath"
	"testing"
	"time"
)

func TestAgentReceiptDurability(t *testing.T) {
	path := filepath.Join(t.TempDir(), "ledger.db")
	l := open(t, path)
	b := binding("send_message", message)
	const reply = `{"sessionId":"accepted"}`
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	raw, err := l.ExecuteAgent(ctx, b.DeviceID, b, message, nil, func() ([]byte, error) {
		r, err := l.Lookup(ctx, b.DeviceID, b.Lookup())
		if err != nil || r.State != Pending {
			t.Fatal("effect without durable claim")
		}
		cancel() // lost connection after dispatch must not lose the receipt
		return []byte(reply), nil
	})
	if err != nil || string(raw) != reply {
		t.Fatal("commit failed", err)
	}
	if err := l.Close(); err != nil {
		t.Fatal(err)
	}
	l = open(t, path)
	neverAgain := func() ([]byte, error) { panic("replayed agent write") }
	raw, err = l.ExecuteAgent(t.Context(), b.DeviceID, b, message, nil, neverAgain)
	if err != nil || string(raw) != reply {
		t.Fatal("receipt lost", err)
	}
	l.now = func() time.Time { return instant.Add(time.Hour) }
	b.IssuedAt = l.now().Format(time.RFC3339Nano)
	_, err = l.ExecuteAgent(t.Context(), b.DeviceID, b, message, nil, neverAgain)
	rejected(t, err, "expired")
}

func TestAgentReceiptCommitFailure(t *testing.T) {
	path := filepath.Join(t.TempDir(), "ledger.db")
	l := open(t, path)
	b := binding("create_task", message)
	// Force a failure after inserting the response, before state transition.
	if _, err := l.db.Exec(`CREATE TRIGGER fail_settle BEFORE UPDATE ON operations
 WHEN NEW.state='succeeded' BEGIN SELECT RAISE(ABORT, 'injected failure'); END`); err != nil {
		t.Fatal(err)
	}
	_, err := l.ExecuteAgent(t.Context(), b.DeviceID, b, message, nil, func() ([]byte, error) { return []byte("{}"), nil })
	if err == nil {
		t.Fatal("reported success without durable commit")
	}
	var n int
	if err = l.db.QueryRow("SELECT count(*) FROM agent_receipts").Scan(&n); err != nil || n != 0 {
		t.Fatal("partial receipt", n, err)
	}
	if err = l.Close(); err != nil {
		t.Fatal(err)
	}
	l = open(t, path)
	r, err := l.Lookup(t.Context(), b.DeviceID, b.Lookup())
	if err != nil || r.State != Uncertain {
		t.Fatal("missing uncertain claim", err)
	}
	_, err = l.ExecuteAgent(t.Context(), b.DeviceID, b, message, nil, func() ([]byte, error) { panic("dispatched uncertain retry") })
	if !errors.Is(err, ErrUnproven) {
		t.Fatal(err)
	}
}
