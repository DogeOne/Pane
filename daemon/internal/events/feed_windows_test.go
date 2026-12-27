package events

import (
	"context"
	"database/sql"
	"encoding/json/v2"
	"errors"
	"net/netip"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"pane/daemon/internal/crypto"
	"pane/daemon/internal/idempotency"
	"pane/daemon/internal/netguard"
	"pane/daemon/internal/scheduler"
)

// scheduler.Encode uses the embedded envelope and agent-events schemas,
// including the sibling idempotency approvalTarget and date-time checks.
func validate(t *testing.T, v any) string {
	t.Helper()
	raw, err := crypto.Canonical(v)
	if err != nil {
		t.Fatal(err)
	}
	if _, err = scheduler.Encode(scheduler.Message{Version: 1, MessageID: "m", RequestID: "r", Lane: scheduler.Control, Payload: raw}); err != nil {
		t.Fatal(string(raw), err)
	}
	return string(raw)
}

func TestWireAndDirectOnly(t *testing.T) {
	l := ledger(t)
	n := publish(t, l, event("ordinary"))
	raw := validate(t, n)
	a := publish(t, l, approval("pending", time.Minute))
	validate(t, a)
	if !strings.Contains(raw, `"thirdPartyPush":false`) || !strings.Contains(raw, `"signalingRelay":false`) || !strings.Contains(raw, `"delivery":"direct_only"`) {
		t.Fatal(raw)
	}
	for _, mutate := range []func(*Event){
		func(e *Event) { e.ThirdPartyPush = true },
		func(e *Event) { e.SignalingRelay = true },
		func(e *Event) { e.Delivery = "push" },
		func(e *Event) { e.Delivery = "" },
		func(e *Event) { e.EventType = AwaitingApproval },
		func(e *Event) { e.ApprovalRef = a.ApprovalRef },
		func(e *Event) { e.EventType = AwaitingReply; e.ApprovalRef = a.ApprovalRef },
		func(e *Event) { e.EventType = "unrecognized" },
		func(e *Event) { e.Agent = "other" },
		func(e *Event) { e.DedupeKey = "wrong key" },
		func(e *Event) { *e = approval("pending", time.Minute); e.ApprovalRef.Version = 0 },
		func(e *Event) {
			*e = approval("pending", time.Minute)
			e.ApprovalRef.ExpiresAt = "2026-12-27T01:02:03+00:00"
		},
	} {
		bad := n
		mutate(&bad.Event)
		if _, _, err := l.Publish(t.Context(), bad.Event); err == nil {
			t.Fatal("published", bad)
		}
		if _, err := json.Marshal(bad); err == nil {
			t.Fatal("serialized", bad)
		}
		forged, err := json.Marshal(notificationWire(bad))
		if err != nil {
			t.Fatal(err)
		}
		var decoded Notification
		if json.Unmarshal(forged, &decoded) == nil {
			t.Fatal("decoded", string(forged))
		}
	}
	for _, bad := range []string{
		strings.Replace(raw, `"seq":1`, `"seq":0`, 1),
		strings.Replace(raw, `"seq":1`, `"seq":1,"seq":1`, 1),
		strings.Replace(raw, `"seq":1`, `"seq":1,"delayed":true`, 1),
		strings.Replace(raw, `"seq":1`, `"seq":1,"approvalRef":null`, 1),
		strings.Replace(raw, `"signalingRelay":false,`, "", 1),
		strings.Replace(raw, "Z\"", "+00:00\"", 1),
	} {
		if _, err := crypto.DecodeWire[Notification]([]byte(bad)); err == nil {
			t.Fatal(bad)
		}
	}
	for _, field := range []string{"thirdPartyPush", "signalingRelay"} {
		if _, err := l.db.Exec(`UPDATE notifications SET payload=json_set(payload,?,json('true'))`, "$."+field); err == nil {
			t.Fatal("SQLite allowed " + field)
		}
	}
	if _, err := l.db.Exec(`UPDATE notifications SET payload=json_set(payload,'$.delivery','relay')`); err == nil {
		t.Fatal("SQLite allowed relay")
	}
	assertBatch(t, catch(t, l, 0, nil), 2, false, 1)
}

func TestCatchUpWire(t *testing.T) {
	for _, s := range []int64{0, 1, crypto.MaxSafeInteger} {
		r := CatchUpRequest{Kind: "catch_up", SinceSeq: s}
		raw := validate(t, r)
		got, err := crypto.DecodeWire[CatchUpRequest]([]byte(raw))
		if err != nil || got != r {
			t.Fatal(err, raw)
		}
	}
	for _, raw := range []string{
		`{"kind":"catch_up"}`,
		`{"kind":"catch_up","sinceSeq":-1}`,
		`{"kind":"catch_up","sinceSeq":9007199254740992}`,
		`{"kind":"catch_up","sinceSeq":1,"latestSeq":3}`,
		`{"kind":"catch_up","sinceSeq":1,"sinceSeq":2}`,
		`{"kind":"notification","sinceSeq":1}`,
	} {
		if _, err := crypto.DecodeWire[CatchUpRequest]([]byte(raw)); err == nil {
			t.Fatal(raw)
		}
	}
}

type routeProbe struct{ netguard.Observation }

func (r routeProbe) Inspect(netip.Addr, netip.Addr) netguard.Observation { return r.Observation }

func directGuard(t *testing.T) (*netguard.Guard, func()) {
	t.Helper()
	proof := netguard.Evidence{InterfacesVerified: true, RoutesVerified: true, ProxyRiskExcluded: true, RedirectRiskExcluded: true}
	guard := netguard.New(routeProbe{netguard.Observation{Evidence: proof, LocalSubnet: true}})
	connect := func() {
		c := guard.Revalidate(t.Context(), func(context.Context) (netguard.Path, error) {
			return netguard.Path{Local: netip.MustParseAddr("192.168.1.2"), Target: netip.MustParseAddr("192.168.1.3"),
				Peer: proof, ConfigVerified: true, State: netguard.LAN, LANPermission: "granted"}, nil
		})
		if !c.TransmissionAllowed {
			t.Fatal(c)
		}
	}
	connect()
	return guard, connect
}

func TestOnlineDisconnectAndDirectReplay(t *testing.T) {
	l := ledger(t)
	guard, connect := directGuard(t)
	var received []Notification
	d := Direct{DeviceID: "phone", Guard: guard, Send: func(ctx context.Context, n Notification) error {
		if err := ctx.Err(); err != nil {
			t.Fatal(err)
		}
		validate(t, n)
		received = append(received, n)
		return nil
	}}
	first, err := l.PublishDirect(t.Context(), event("one"), d)
	if err != nil || len(received) != 1 || first != received[0] {
		t.Fatal(first, err)
	}
	duplicate := event("one")
	if retry, err := l.PublishDirect(t.Context(), duplicate, d); err != nil || retry != first || len(received) != 1 {
		t.Fatal(retry, err)
	}
	duplicate.EventType = AwaitingReply
	if retry, err := l.PublishDirect(t.Context(), duplicate, d); !errors.Is(err, ErrConflict) || retry != (Notification{}) || len(received) != 1 {
		t.Fatal("conflicting retry", retry, err)
	}
	guard.Changed()
	reply := event("two")
	reply.EventType = AwaitingReply
	second, err := l.PublishDirect(t.Context(), reply, d)
	if !errors.Is(err, ErrOffline) || second.Seq != 2 || len(received) != 1 {
		t.Fatal(second, err)
	}
	connect()
	b := catch(t, l, first.Seq, nil)
	assertBatch(t, b, 2, false, 2)
	d.DeviceID = "other"
	if !errors.Is(l.SendDirect(t.Context(), second, d), ErrDeviceMismatch) {
		t.Fatal("wrong device")
	}
	d.DeviceID = "phone"
	if err = l.SendDirect(t.Context(), b.Items[0].Notification, d); err != nil || len(received) != 2 || received[1] != second {
		t.Fatal(received, err)
	}

	foreign := publish(t, ledger(t), event("another_device"))
	if err := l.SendDirect(t.Context(), foreign, d); err == nil {
		t.Fatal("forwarded an event from another ledger")
	}
	pending := true
	d.CheckApproval = func(_ context.Context, _ string, ref idempotency.ApprovalTarget) (idempotency.ApprovalTarget, bool, error) {
		return ref, pending, nil
	}
	publish(t, l, approval("check_again", time.Minute))
	b = catch(t, l, 2, d.CheckApproval)
	assertBatch(t, b, 3, false, 3)
	pending = false
	if err := l.SendDirect(t.Context(), b.Items[0].Notification, d); !errors.Is(err, ErrStale) || len(received) != 2 {
		t.Fatal("desktop already handled approval", err)
	}
	pending = true
	if _, err := l.PublishDirect(t.Context(), approval("online", time.Minute), d); err != nil || len(received) != 3 {
		t.Fatal("missing current online approval", err)
	}
	d.Send = func(ctx context.Context, n Notification) error {
		guard.Offline()
		if ctx.Err() == nil {
			t.Fatal("revocation failed to interrupt I/O")
		}
		return ctx.Err()
	}
	if _, err = l.PublishDirect(t.Context(), event("three"), d); !errors.Is(err, context.Canceled) {
		t.Fatal(err)
	}
	assertBatch(t, catch(t, l, 4, nil), 5, false, 5)
}

func TestDirectDeviceMismatchBeforePublish(t *testing.T) {
	l := ledger(t)
	stored := publish(t, l, approval("existing", time.Minute))
	guard, _ := directGuard(t)
	d := Direct{DeviceID: "other", Guard: guard, Send: func(context.Context, Notification) error {
		t.Fatal("wrong device reached sink")
		return nil
	}}
	for _, e := range []Event{event("new"), approval("existing", time.Minute), event("existing")} {
		if n, err := l.PublishDirect(t.Context(), e, d); !errors.Is(err, ErrDeviceMismatch) || n != (Notification{}) {
			t.Fatal(n, err)
		}
	}
	if err := l.SendDirect(t.Context(), Notification{}, d); !errors.Is(err, ErrDeviceMismatch) {
		t.Fatal(err)
	}
	b, err := l.snapshot(t.Context(), 0)
	if err != nil || len(b.Items) != 1 || b.LatestSeq != 1 || b.Items[0].Notification.EventID != stored.EventID {
		t.Fatal(b, err)
	}
	for i, offline := range []Direct{{}, {DeviceID: "phone"}} {
		n, err := l.PublishDirect(t.Context(), event([]string{"new", "next"}[i]), offline)
		if !errors.Is(err, ErrOffline) || n.Seq != int64(i+2) {
			t.Fatal(n, err)
		}
	}
}

func TestOpenPrunesBeforeDirectReplay(t *testing.T) {
	for _, tc := range []struct {
		name   string
		limits Retention
	}{
		{"count", Retention{time.Hour, 1}},
		{"age", Retention{time.Minute, 32}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			path := filepath.Join(t.TempDir(), "events.db")
			l := open(t, path, limits)
			l.now = func() time.Time { return instant.Add(-time.Minute) }
			first := publish(t, l, event("first"))
			l.now = func() time.Time { return instant }
			second := publish(t, l, event("second"))
			if err := l.Close(); err != nil {
				t.Fatal(err)
			}
			l = open(t, path, tc.limits)
			var pruned int64
			if err := l.db.QueryRow("SELECT pruned_through_seq FROM event_cursor").Scan(&pruned); err != nil || pruned != 1 {
				t.Fatal(err, pruned)
			}
			guard, _ := directGuard(t)
			var received []int64
			d := Direct{DeviceID: "phone", Guard: guard, Send: func(_ context.Context, n Notification) error {
				received = append(received, n.Seq)
				return nil
			}}
			if err := l.SendDirect(t.Context(), first, d); !errors.Is(err, sql.ErrNoRows) {
				t.Fatal(err)
			}
			if err := l.SendDirect(t.Context(), second, d); err != nil || !slices.Equal(received, []int64{2}) {
				t.Fatal(err, received)
			}
		})
	}
}

func TestPublishDirectCommitOrder(t *testing.T) {
	for _, result := range []string{"delivered", "suppressed", "failed", "revoked"} {
		t.Run(result, func(t *testing.T) {
			l := ledger(t)
			ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
			defer cancel()
			guard, _ := directGuard(t)
			checking, release := make(chan struct{}), make(chan struct{})
			var mu sync.Mutex
			var received []int64
			sinkErr := errors.New("sink failure")
			d := Direct{DeviceID: "phone", Guard: guard,
				CheckApproval: func(ctx context.Context, _ string, a idempotency.ApprovalTarget) (idempotency.ApprovalTarget, bool, error) {
					close(checking)
					select {
					case <-release:
						return a, result != "suppressed", nil
					case <-ctx.Done():
						return a, false, ctx.Err()
					}
				},
				Send: func(_ context.Context, n Notification) error {
					if n.Seq == 1 && result == "failed" {
						return sinkErr
					}
					mu.Lock()
					received = append(received, n.Seq)
					mu.Unlock()
					return nil
				},
			}
			start := func(e Event) <-chan error {
				done := make(chan error, 1)
				go func() {
					_, err := l.PublishDirect(ctx, e, d)
					done <- err
				}()
				return done
			}
			first := start(approval("approval", time.Minute))
			select {
			case <-checking:
			case <-ctx.Done():
				t.Fatal(ctx.Err())
			}
			second := start(event("completion"))
			// Observe the second commit while the authority is still blocked.
			for {
				var high int64
				if err := l.db.QueryRowContext(ctx, "SELECT latest_seq FROM event_cursor").Scan(&high); err != nil {
					t.Fatal(err)
				}
				if high == 2 {
					break
				}
				time.Sleep(time.Millisecond)
			}
			select {
			case err := <-second:
				t.Fatal("second overtook blocked approval", err)
			default:
			}
			if result == "revoked" {
				guard.Offline()
			}
			close(release)
			wait := func(done <-chan error) error {
				select {
				case err := <-done:
					return err
				case <-ctx.Done():
					t.Fatal(ctx.Err())
					return nil
				}
			}
			err1, err2 := wait(first), wait(second)
			want := []int64{1, 2}
			var wantErr1, wantErr2 error
			switch result {
			case "suppressed":
				want, wantErr1 = []int64{2}, ErrStale
			case "failed":
				want, wantErr1 = []int64{2}, sinkErr
			case "revoked":
				want, wantErr1, wantErr2 = nil, context.Canceled, ErrOffline
			}
			if !errors.Is(err1, wantErr1) || !errors.Is(err2, wantErr2) || !slices.Equal(received, want) {
				t.Fatalf("delivered %v, errors %v and %v", received, err1, err2)
			}
		})
	}
}

func TestCloseDrainsBeforeReopen(t *testing.T) {
	for _, tc := range []struct {
		name                      string
		replay, blockSend, queued bool
	}{
		{name: "live_approval"},
		{name: "replay_approval", replay: true},
		{name: "live_send", blockSend: true},
		{name: "replay_send", replay: true, blockSend: true},
		{name: "queued_behind_approval", queued: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
			defer cancel()
			path := filepath.Join(t.TempDir(), "events.db")
			old := open(t, path, limits)
			guard, _ := directGuard(t)
			entered := make(chan context.Context, 1)
			release := make(chan struct{})
			unblock := sync.OnceFunc(func() { close(release) })
			defer unblock()
			// Deliberately ignore cancellation until the test releases us.
			block := func(callback context.Context) {
				entered <- callback
				<-release
			}
			var received []int64
			d := Direct{DeviceID: "phone", Guard: guard,
				CheckApproval: func(callback context.Context, _ string, a idempotency.ApprovalTarget) (idempotency.ApprovalTarget, bool, error) {
					if !tc.blockSend {
						block(callback)
					}
					return a, true, nil
				},
				Send: func(callback context.Context, n Notification) error {
					if tc.blockSend && n.Seq == 1 {
						block(callback)
					}
					received = append(received, n.Seq)
					return nil
				},
			}
			wait := func(result <-chan error, want error) {
				t.Helper()
				select {
				case err := <-result:
					if !errors.Is(err, want) {
						t.Fatalf("got %v, want %v", err, want)
					}
				case <-ctx.Done():
					t.Fatal(ctx.Err())
				}
			}
			first := make(chan error, 1)
			e := approval("one", time.Minute)
			if tc.replay {
				n := publish(t, old, e)
				go func() { first <- old.SendDirect(ctx, n, d) }()
			} else {
				go func() { _, err := old.PublishDirect(ctx, e, d); first <- err }()
			}
			var callback context.Context
			select {
			case callback = <-entered:
			case <-ctx.Done():
				t.Fatal(ctx.Err())
			}
			snapshot, err := old.snapshot(ctx, 0)
			if err != nil || len(snapshot.Items) != 1 {
				t.Fatal(snapshot, err)
			}
			queued := make(chan error, 1)
			if tc.queued {
				go func() { _, err := old.PublishDirect(ctx, event("queued"), d); queued <- err }()
				for {
					old.liveMu.Lock()
					count := old.live.Len()
					old.liveMu.Unlock()
					if count == 2 {
						break
					}
					if ctx.Err() != nil {
						t.Fatal(ctx.Err())
					}
					time.Sleep(time.Millisecond)
				}
			}
			closed := make(chan error, 1)
			go func() { closed <- old.Close() }()
			select {
			case <-callback.Done():
			case err := <-closed:
				t.Fatalf("Close returned during callback: %v", err)
			case <-ctx.Done():
				t.Fatal("Close did not cancel the callback")
			}
			if tc.queued {
				wait(queued, context.Canceled)
			}
			late := Direct{DeviceID: "phone"}
			if _, err := old.PublishDirect(ctx, event("late"), late); !errors.Is(err, context.Canceled) {
				t.Fatal("live admission during shutdown", err)
			}
			if err := old.SendDirect(ctx, snapshot.Items[0].Notification, late); !errors.Is(err, context.Canceled) {
				t.Fatal("replay admission during shutdown", err)
			}
			if other, err := Open(path, "phone", limits); err == nil {
				other.Close()
				t.Fatal("opener lock released during callback")
			}
			select {
			case err := <-closed:
				t.Fatalf("Close did not drain callback: %v", err)
			default:
			}

			unblock()
			wait(closed, nil)
			// Reopen immediately, before joining the publisher. Reuse the
			// exact same guard and sink to expose late delivery from old.
			next := open(t, path, limits)
			n, err := next.PublishDirect(ctx, event("completion"), d)
			want := []int64{2}
			if tc.queued {
				want = []int64{3}
			}
			if tc.blockSend {
				wait(first, nil)
				want = []int64{1, 2}
			} else {
				wait(first, context.Canceled)
			}
			if err != nil || n.Seq != want[len(want)-1] || !slices.Equal(received, want) {
				t.Fatalf("reopened seq=%d sink=%v err=%v", n.Seq, received, err)
			}
		})
	}
}
