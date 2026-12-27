package events

import (
	"context"
	"errors"
	"fmt"
	"path/filepath"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"pane/daemon/internal/crypto"
	"pane/daemon/internal/idempotency"
)

var instant = time.Date(2026, 12, 27, 1, 2, 3, 400, time.FixedZone("local", 8*3600))
var limits = Retention{MaxAge: time.Hour, MaxCount: 32}

func open(t *testing.T, path string, r Retention) *Ledger {
	t.Helper()
	l, err := openLedger(path, "phone", r, func() time.Time { return instant })
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if err := l.Close(); err != nil {
			t.Error(err)
		}
	})
	return l
}
func ledger(t *testing.T) *Ledger {
	t.Helper()
	return open(t, filepath.Join(t.TempDir(), "events.db"), limits)
}

func event(key string) Event {
	return Event{Agent: "codex", DedupeKey: key, EventType: Completed, Delivery: DirectOnly}
}

func approval(key string, ttl time.Duration) Event {
	return Event{Agent: "antigravity", DedupeKey: key, EventType: AwaitingApproval, Delivery: DirectOnly,
		ApprovalRef: &idempotency.ApprovalTarget{AgentInstance: "instance", SessionID: "thread", TurnID: "turn", ApprovalID: key,
			Version: 1, ExpiresAt: instant.Add(ttl).UTC().Format(time.RFC3339Nano)}}
}

func publish(t *testing.T, l *Ledger, e Event) Notification {
	t.Helper()
	n, fresh, err := l.Publish(t.Context(), e)
	if err != nil || !fresh {
		t.Fatal(n, fresh, err)
	}
	return n
}

func assertBatch(t *testing.T, b Batch, latest int64, gap bool, seqs ...int64) {
	t.Helper()
	if b.LatestSeq != latest || b.HistoryIncomplete != gap || len(b.Items) != len(seqs) {
		t.Fatalf("unexpected batch %+v", b)
	}
	for i, seq := range seqs {
		v := b.Items[i]
		if !v.Delayed || v.Notification.Seq != seq || !v.Notification.valid() {
			t.Fatal(v)
		}
	}
}
func catch(t *testing.T, l *Ledger, since int64, check ApprovalChecker) Batch {
	t.Helper()
	b, err := l.CatchUp(t.Context(), since, check)
	if err != nil {
		t.Fatal(err)
	}
	return b
}

func TestWALRetentionAndRestart(t *testing.T) {
	path := filepath.Join(t.TempDir(), "events.db")
	r := Retention{MaxAge: time.Minute, MaxCount: 2}
	l := open(t, path, r)
	var mode string
	if l.db.QueryRow("PRAGMA journal_mode").Scan(&mode) != nil || mode != "wal" {
		t.Fatal(mode)
	}
	if other, err := Open(path, "phone", r); err == nil {
		other.Close()
		t.Fatal("second live opener")
	}
	assertBatch(t, catch(t, l, 0, nil), 0, false)
	var last Notification
	for i := int64(1); i <= 4; i++ {
		last = publish(t, l, event(fmt.Sprint(i)))
		if last.Seq != i || last.OccurredAt != instant.UTC().Format(time.RFC3339Nano) {
			t.Fatal(last)
		}
	}
	var oldest, pruned, count int64
	if err := l.db.QueryRow("SELECT oldest_retained_seq,pruned_through_seq,(SELECT count(*) FROM notifications) FROM event_cursor").Scan(&oldest, &pruned, &count); err != nil || oldest != 3 || pruned != 2 || count != 2 {
		t.Fatal(err, oldest, pruned, count)
	}
	if err := l.Close(); err != nil {
		t.Fatal(err)
	}
	if other, err := Open(path, "other", r); err == nil {
		other.Close()
		t.Fatal("device mixup")
	}
	l = open(t, path, r)
	retry, fresh, err := l.Publish(t.Context(), event("4"))
	if err != nil || fresh || retry != last {
		t.Fatal(retry, fresh, err)
	}
	assertBatch(t, catch(t, l, 0, nil), 4, true, 3, 4)
	assertBatch(t, catch(t, l, 1, nil), 4, true, 3, 4)
	assertBatch(t, catch(t, l, 2, nil), 4, false, 3, 4)
	assertBatch(t, catch(t, l, 3, nil), 4, false, 4)
	assertBatch(t, catch(t, l, 4, nil), 4, false)
	assertBatch(t, catch(t, l, 5, nil), 4, true)
	l.now = func() time.Time { return instant.Add(r.MaxAge - time.Nanosecond) }
	assertBatch(t, catch(t, l, 0, nil), 4, true, 3, 4)
	l.now = func() time.Time { return instant.Add(r.MaxAge) }
	if err := l.Prune(t.Context()); err != nil {
		t.Fatal(err)
	}
	if err := l.Close(); err != nil {
		t.Fatal(err)
	}
	l = open(t, path, r)
	assertBatch(t, catch(t, l, 0, nil), 4, true)
	assertBatch(t, catch(t, l, 4, nil), 4, false)
	if n := publish(t, l, event("new")); n.Seq != 5 {
		t.Fatal(n)
	}
	assertBatch(t, catch(t, l, 0, nil), 5, true, 5)
}

func TestDedupePayloadConflict(t *testing.T) {
	l := ledger(t)
	first := publish(t, l, approval("same", time.Minute))
	// A separate pointer with the same six values is a retry.
	retry, fresh, err := l.Publish(t.Context(), approval("same", time.Minute))
	if err != nil || fresh || retry.Seq != 1 || retry.EventID != first.EventID || *retry.ApprovalRef != *first.ApprovalRef {
		t.Fatal(retry, fresh, err)
	}
	for _, change := range []func(*Event){
		func(e *Event) { e.ApprovalRef.Version++ },
		func(e *Event) { e.ApprovalRef.ExpiresAt = instant.Add(time.Hour).UTC().Format(time.RFC3339Nano) },
		func(e *Event) { e.ApprovalRef.SessionID = "other" },
		func(e *Event) { e.Agent = "codex" },
		func(e *Event) { e.EventType = AwaitingReply; e.ApprovalRef = nil },
	} {
		e := approval("same", time.Minute)
		change(&e)
		n, fresh, err := l.Publish(t.Context(), e)
		if !errors.Is(err, ErrConflict) || fresh || n != (Notification{}) {
			t.Fatal(n, fresh, err)
		}
	}
	if n := publish(t, l, event("next")); n.Seq != 2 {
		t.Fatal(n)
	}
}

func TestPrunedCursorBoundary(t *testing.T) {
	l := open(t, filepath.Join(t.TempDir(), "events.db"), Retention{time.Hour, 2})
	for i := range 4 {
		publish(t, l, event(fmt.Sprint(i)))
	}
	for _, since := range []int64{0, 1, 2} {
		assertBatch(t, catch(t, l, since, nil), 4, since < 2, 3, 4)
	}
	l.now = func() time.Time { return instant.Add(time.Hour) }
	assertBatch(t, catch(t, l, 3, nil), 4, true)
	assertBatch(t, catch(t, l, 4, nil), 4, false)
}

func TestConcurrentDeduplication(t *testing.T) {
	l := ledger(t)
	var wg sync.WaitGroup
	var created atomic.Int64
	ids := make([]string, 32)
	for i := range ids {
		wg.Go(func() {
			n, fresh, err := l.Publish(t.Context(), event("one"))
			if err != nil || n.Seq != 1 {
				t.Error(err, n)
				return
			}
			if fresh {
				created.Add(1)
			}
			ids[i] = n.EventID
		})
	}
	wg.Wait()
	if created.Load() != 1 {
		t.Fatal(created.Load())
	}
	for _, id := range ids {
		if id != ids[0] {
			t.Fatal(ids)
		}
	}
	if n := publish(t, l, event("two")); n.Seq != 2 || n.EventID == ids[0] {
		t.Fatal(n)
	}
	assertBatch(t, catch(t, l, 0, nil), 2, false, 1, 2)
}

func TestApprovalFiltering(t *testing.T) {
	l := ledger(t)
	for _, key := range []string{"pending", "handled", "superseded", "offline", "unknown", "changed_turn", "expires_during_check"} {
		ttl := time.Minute
		if key == "expires_during_check" {
			ttl = time.Second
		}
		publish(t, l, approval(key, ttl))
	}
	publish(t, l, approval("expired", -time.Second))
	publish(t, l, event("done"))
	assertBatch(t, catch(t, l, 0, nil), 9, false, 9)
	checks := 0
	b := catch(t, l, 0, func(ctx context.Context, agent string, a idempotency.ApprovalTarget) (idempotency.ApprovalTarget, bool, error) {
		if agent != "antigravity" {
			t.Fatal(agent)
		}
		checks++
		switch a.ApprovalID {
		case "handled":
			return a, false, nil
		case "superseded":
			a.Version++
		case "changed_turn":
			a.TurnID = "next"
		case "offline":
			return a, true, errors.New("cannot verify")
		case "unknown":
			return idempotency.ApprovalTarget{}, true, nil
		case "expired":
			// An authority call may touch the ledger, and a later query
			// can outlast an earlier approval. Keep the original snapshot.
			l.now = func() time.Time { return instant.Add(time.Second) }
			publish(t, l, event("later"))
		}
		return a, true, nil
	})
	if checks != 8 {
		t.Fatal(checks)
	}
	assertBatch(t, b, 9, false, 1, 9)
	assertBatch(t, catch(t, l, b.LatestSeq, nil), 10, false, 10)
}

func TestAgePruningWithoutNewEvents(t *testing.T) {
	l := ledger(t)
	publish(t, l, event("old"))
	l.now = func() time.Time { return instant.Add(time.Minute) }
	publish(t, l, event("new"))
	l.now = func() time.Time { return instant.Add(limits.MaxAge) }
	assertBatch(t, catch(t, l, 0, nil), 2, true, 2)
	l.now = func() time.Time { return instant.Add(limits.MaxAge + time.Minute) }
	assertBatch(t, catch(t, l, 0, nil), 2, true)
}

func TestLimitsAndOverflow(t *testing.T) {
	for _, r := range []Retention{{}, {time.Second, 0}, {0, 1}, {time.Minute, -1}} {
		if l, err := Open(filepath.Join(t.TempDir(), "bad.db"), "phone", r); err == nil {
			l.Close()
			t.Fatal(r)
		}
	}
	l := ledger(t)
	for _, since := range []int64{-1, crypto.MaxSafeInteger + 1} {
		if _, err := l.CatchUp(t.Context(), since, nil); err == nil {
			t.Fatal(since)
		}
	}
	if _, err := l.db.Exec("UPDATE event_cursor SET latest_seq=?,pruned_through_seq=?", crypto.MaxSafeInteger-1, crypto.MaxSafeInteger-1); err != nil {
		t.Fatal(err)
	}
	if n := publish(t, l, event("last")); n.Seq != crypto.MaxSafeInteger {
		t.Fatal(n)
	}
	if _, _, err := l.Publish(t.Context(), event("overflow")); err == nil {
		t.Fatal("wrapped")
	}
	assertBatch(t, catch(t, l, 0, nil), crypto.MaxSafeInteger, true, crypto.MaxSafeInteger)
}
