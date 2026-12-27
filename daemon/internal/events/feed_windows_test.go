package events

import (
	"context"
	"encoding/json/v2"
	"errors"
	"net/netip"
	"strings"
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

func TestOnlineDisconnectAndDirectReplay(t *testing.T) {
	l := ledger(t)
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
	duplicate.EventType = AwaitingReply
	if retry, err := l.PublishDirect(t.Context(), duplicate, d); err != nil || retry != first || len(received) != 1 {
		t.Fatal(retry, err)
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
	if !errors.Is(l.SendDirect(t.Context(), second, d), ErrOffline) {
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
