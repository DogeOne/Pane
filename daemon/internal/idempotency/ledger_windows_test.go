package idempotency

import (
	"context"
	"database/sql"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"pane/daemon/internal/crypto"
)

var instant = time.Date(2026, 12, 27, 1, 2, 3, 400, time.UTC)
var message = Body{"chat", map[string]string{"text": "test"}}

func binding(op string, body Body) Binding {
	d, _ := body.Digest(op)
	b := Binding{"k", "phone", op, d, instant.Format(time.RFC3339Nano), 60, nil}
	if a, ok := body.Target.(ApprovalTarget); ok {
		b.ApprovalRef = &a
	}
	return b
}
func open(t *testing.T, path string) *Ledger {
	t.Helper()
	l, err := Open(path)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { l.Close() })
	l.now = func() time.Time { return instant }
	return l
}
func ledger(t *testing.T) *Ledger { return open(t, filepath.Join(t.TempDir(), "ledger.db")) }
func rejected(t *testing.T, err error, code string) {
	t.Helper()
	var e *Rejection
	if !errors.As(err, &e) || e.Kind != "rejection" || e.Code != code {
		t.Fatalf("want %s, got %v", code, err)
	}
}
func never(context.Context) (State, error) { panic("effect replayed") }

func TestBeforeSubmitAndLostReceipt(t *testing.T) {
	l := ledger(t)
	var fk int
	var wal string
	if l.db.QueryRow("PRAGMA foreign_keys").Scan(&fk) != nil || fk != 1 || l.db.QueryRow("PRAGMA journal_mode").Scan(&wal) != nil || wal != "wal" {
		t.Fatal("sqlite policy")
	}
	b := binding("send_message", message)
	aborted, cancel := context.WithCancel(t.Context())
	cancel()
	if _, err := l.Execute(aborted, b.DeviceID, b, message, nil, never); err == nil {
		t.Fatal("accepted canceled")
	}
	if _, err := l.Lookup(t.Context(), b.DeviceID, b.Lookup()); !errors.Is(err, sql.ErrNoRows) {
		t.Fatal(err)
	}
	r, err := l.Execute(t.Context(), b.DeviceID, b, message, nil, func(ctx context.Context) (State, error) {
		seen, err := l.Lookup(ctx, b.DeviceID, b.Lookup())
		if err != nil || seen.State != Pending {
			t.Fatal("side effect before registration", err)
		}
		retry, err := l.Execute(ctx, b.DeviceID, b, message, nil, never)
		if err != nil || retry.State != Pending {
			t.Fatal(err)
		}
		return Succeeded, nil
	})
	if err != nil || r.State != Succeeded {
		t.Fatal(r, err)
	}
	retry, err := l.Execute(t.Context(), b.DeviceID, b, message, nil, never)
	if err != nil || r != retry {
		t.Fatal(retry, err)
	}
	_, err = l.Lookup(t.Context(), "other", b.Lookup())
	rejected(t, err, "device_mismatch")
	_, err = l.Execute(t.Context(), "other", b, message, nil, never)
	rejected(t, err, "device_mismatch")
	b.DeviceID = "desktop"
	r, err = l.Execute(t.Context(), "desktop", b, message, nil, func(context.Context) (State, error) { return Failed, nil })
	if err != nil || r.State != Failed {
		t.Fatal(r, err)
	}
	r, err = l.Execute(t.Context(), "desktop", b, message, nil, never)
	if err != nil || r.State != Failed {
		t.Fatal(r, err)
	}
}

func TestCrashUncertainAuthoritativeRecovery(t *testing.T) {
	b := binding("send_message", message)
	if path := os.Getenv("PANE_TEST_CRASH_LEDGER"); path != "" {
		l := open(t, path)
		l.Execute(t.Context(), b.DeviceID, b, message, nil, func(context.Context) (State, error) {
			if other, err := Open(path); err == nil {
				other.Close()
				t.Fatal("live recovery")
			}
			if err := os.WriteFile(path+".submitted", []byte("sent"), 0600); err != nil {
				t.Fatal(err)
			}
			os.Exit(43) // after submitting, before receipt or SQLite close
			return Succeeded, nil
		})
		t.Fatal("missing crash")
	}
	path := filepath.Join(t.TempDir(), "db")
	child := exec.CommandContext(t.Context(), os.Args[0], "-test.run=^TestCrashUncertainAuthoritativeRecovery$")
	child.Env = append(os.Environ(), "PANE_TEST_CRASH_LEDGER="+path)
	out, err := child.CombinedOutput()
	var failure *exec.ExitError
	if !errors.As(err, &failure) || failure.ExitCode() != 43 {
		t.Fatalf("crash helper: %v %s", err, out)
	}
	if data, err := os.ReadFile(path + ".submitted"); err != nil || string(data) != "sent" {
		t.Fatal("missing effect")
	}
	l := open(t, path)
	r, err := l.Execute(t.Context(), b.DeviceID, b, message, nil, never)
	if err != nil || r.State != Uncertain {
		t.Fatal(r, err)
	}
	for _, proof := range []bool{false, true} {
		r, err = l.Reconcile(t.Context(), b.DeviceID, b.Lookup(), func(context.Context, Record) (State, bool, error) { return Succeeded, proof, nil })
		if proof && (err != nil || r.State != Succeeded) || !proof && (!errors.Is(err, ErrUnproven) || r.State != Uncertain) {
			t.Fatal(r, err)
		}
	}
}

func TestConflictAndExpiry(t *testing.T) {
	l := ledger(t)
	b := binding("send_message", message)
	ctx := t.Context()
	if _, err := l.Execute(ctx, b.DeviceID, b, message, nil, func(context.Context) (State, error) { return Succeeded, nil }); err != nil {
		t.Fatal(err)
	}
	changed := Body{"chat", map[string]string{"text": "changed"}}
	for _, x := range []struct {
		b    Binding
		body Body
	}{{b, changed}, {binding("send_message", changed), changed}, {binding("interrupt", message), message}} {
		_, err := l.Execute(ctx, b.DeviceID, x.b, x.body, nil, never)
		rejected(t, err, "idempotency_conflict")
	}
	l.now = func() time.Time { return instant.Add(time.Minute + 1) }
	_, err := l.Lookup(ctx, b.DeviceID, b.Lookup())
	rejected(t, err, "expired")
	fresh := b
	fresh.TTLSeconds = crypto.MaxSafeInteger
	_, err = l.Execute(ctx, b.DeviceID, fresh, message, nil, never)
	rejected(t, err, "expired")
	b.IdempotencyKey = "old"
	_, err = l.Execute(ctx, b.DeviceID, b, message, nil, never)
	rejected(t, err, "expired")
	b.TTLSeconds = crypto.MaxSafeInteger
	_, err = l.Execute(ctx, b.DeviceID, b, message, nil, never)
	rejected(t, err, "expired")
}

func approval() ApprovalTarget {
	return ApprovalTarget{"agent", "session", "turn", "approval", 2, instant.Add(time.Minute).Format(time.RFC3339Nano)}
}
func live(_ context.Context, a ApprovalTarget) (ApprovalTarget, bool, bool, error) {
	return a, true, true, nil
}

func TestDesktopPhoneSingleClaim(t *testing.T) {
	l := ledger(t)
	body := Body{approval(), struct{}{}}
	var calls atomic.Int32
	results := make(chan error, 2)
	start := make(chan struct{})
	for device, op := range map[string]string{"phone": "approve", "desktop": "deny"} {
		go func() {
			b := binding(op, body)
			b.DeviceID = device
			<-start
			_, err := l.Execute(t.Context(), device, b, body, live, func(context.Context) (State, error) { calls.Add(1); return Succeeded, nil })
			results <- err
		}()
	}
	close(start)
	first, second := <-results, <-results
	if first != nil {
		first, second = second, first
	}
	if first != nil || calls.Load() != 1 {
		t.Fatal(first, second, calls.Load())
	}
	rejected(t, second, "already_claimed")
}
func TestStaleApprovalAndChangedRef(t *testing.T) {
	l := ledger(t)
	a := approval()
	body := Body{a, struct{}{}}
	b := binding("approve", body)
	b.TTLSeconds = 120 // isolate the approval's earlier deadline
	for _, mode := range []string{"resolved", "superseded", "expired", "different_turn", "unverified", "unavailable"} {
		l.now = func() time.Time { return instant }
		if mode == "expired" {
			l.now = func() time.Time { return instant.Add(time.Minute) }
		}
		_, err := l.Execute(t.Context(), "phone", b, body, func(_ context.Context, x ApprovalTarget) (ApprovalTarget, bool, bool, error) {
			if mode == "superseded" {
				x.Version++
			}
			if mode == "different_turn" {
				x.TurnID = "changed"
			}
			if mode == "unavailable" {
				return x, true, true, context.Canceled
			}
			return x, mode != "resolved", mode != "unverified", nil
		}, never)
		rejected(t, err, "stale_approval")
	}
	_, err := l.Execute(t.Context(), "phone", b, body, live, func(context.Context) (State, error) { return Succeeded, nil })
	if err != nil {
		t.Fatal(err)
	}
	a.Version++
	body.Target = a
	_, err = l.Execute(t.Context(), "phone", binding("approve", body), body, live, never)
	rejected(t, err, "idempotency_conflict")
}

func TestApprovalExpiresDuringRegistration(t *testing.T) {
	for _, tc := range []struct {
		name            string
		validAfterCheck int
	}{
		{"before_commit", 1}, {"before_dispatch", 2},
	} {
		t.Run(tc.name, func(t *testing.T) {
			l := ledger(t)
			a := approval()
			a.ExpiresAt = instant.Add(time.Second).Format(time.RFC3339Nano)
			body := Body{a, struct{}{}}
			b := binding("approve", body)
			checked := false
			ticks := 0
			l.now = func() time.Time {
				if checked {
					ticks++
					if ticks > tc.validAfterCheck {
						return instant.Add(2 * time.Second)
					}
				}
				return instant
			}
			_, err := l.Execute(t.Context(), b.DeviceID, b, body, func(ctx context.Context, ref ApprovalTarget) (ApprovalTarget, bool, bool, error) {
				checked = true
				return live(ctx, ref)
			}, never)
			rejected(t, err, "stale_approval")
			if !checked {
				t.Fatal("authority wasn't consulted")
			}
			r, err := l.Lookup(t.Context(), b.DeviceID, b.Lookup())
			if tc.name == "before_commit" {
				if !errors.Is(err, sql.ErrNoRows) {
					t.Fatal("reservation survived rollback", r, err)
				}
			} else if err != nil || r.State != Failed {
				t.Fatal("committed reservation not settled", r, err)
			}
			var claims int
			if err := l.db.QueryRow("SELECT count(*) FROM approval_claims").Scan(&claims); err != nil || claims != 0 {
				t.Fatal("claim stranded", claims, err)
			}
		})
	}
}

func TestExclusiveTTLDeadline(t *testing.T) {
	l := ledger(t)
	b := binding("send_message", message)
	ctx := t.Context()
	deadline := instant.Add(time.Minute)
	l.now = func() time.Time { return deadline.Add(-time.Nanosecond) }
	if _, err := l.Execute(ctx, b.DeviceID, b, message, nil, func(context.Context) (State, error) { return Succeeded, nil }); err != nil {
		t.Fatal(err)
	}
	l.now = func() time.Time { return deadline }
	_, err := l.Lookup(ctx, b.DeviceID, b.Lookup())
	rejected(t, err, "expired")
	_, err = l.Execute(ctx, b.DeviceID, b, message, nil, never)
	rejected(t, err, "expired")
	b.IdempotencyKey = "first_seen_at_deadline"
	_, err = l.Execute(ctx, b.DeviceID, b, message, nil, never)
	rejected(t, err, "expired")
	b.TTLSeconds++
	_, err = l.Execute(ctx, b.DeviceID, b, message, nil, never)
	rejected(t, err, "expired")
}

func TestBindingWire(t *testing.T) {
	a := approval()
	for _, op := range strings.Fields("mkdir rename copy move recycle upload_commit create_task send_message send_attachment approve deny interrupt") {
		b := binding(op, message)
		if op == "approve" || op == "deny" {
			b.ApprovalRef = &a
		}
		if b.Validate() != nil {
			t.Fatal(op)
		}
		raw, _ := crypto.Canonical(Record{"record", b, Pending})
		if _, err := crypto.DecodeWire[Record](raw); err != nil {
			t.Fatal(err)
		}
		if b.ApprovalRef != nil {
			b.ApprovalRef = nil
		} else {
			b.ApprovalRef = &a
		}
		if b.Validate() == nil {
			t.Fatal(op)
		}
	}
	for _, f := range []func(*Binding){
		func(b *Binding) { b.TTLSeconds = 0 }, func(b *Binding) { b.TTLSeconds = 1 << 53 },
		func(b *Binding) { b.DeviceID = "a b" }, func(b *Binding) { b.IdempotencyKey = "" },
		func(b *Binding) { b.OpType = "unknown" }, func(b *Binding) { b.IssuedAt = "2026-01-01T00:00:00+00:00" },
		func(b *Binding) { b.PayloadDigest = strings.Repeat("F", 64) },
	} {
		b := binding("mkdir", message)
		f(&b)
		if b.Validate() == nil {
			t.Fatal(b)
		}
	}
}
