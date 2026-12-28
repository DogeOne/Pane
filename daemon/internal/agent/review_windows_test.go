package agent

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"pane/daemon/internal/agent/testdata/peer"
	"pane/daemon/internal/events"
	"pane/daemon/internal/idempotency"
)

func TestWriteReceiptsSurviveReopen(t *testing.T) {
	ctx := t.Context()
	dir, workspace := t.TempDir(), t.TempDir()
	ch := make(chan events.Event, 8)
	var launches atomic.Int32
	var m *Manager
	opts := Options{DataDir: dir, OnEvent: func(e events.Event) { ch <- e }, Command: func(provider string) *exec.Cmd {
		launches.Add(1)
		rec, err := m.ledger.Lookup(ctx, "phone", idempotency.Lookup{Kind: "lookup", DeviceID: "phone", IdempotencyKey: "first"})
		if err != nil || rec.State != idempotency.Pending {
			t.Error("CLI launch before durable reservation")
		}
		return peer.Command(provider)
	}}
	m = NewManager(opts)
	defer m.Close()
	create := CreateRequest{Provider: Codex, CWD: workspace, Prompt: "hello", IdempotencyKey: "first"}
	created, err := m.Create(ctx, "phone", create)
	if err != nil {
		t.Fatal(err)
	}
	nextEvent(t, ch, TurnCompleted)
	send := SendRequest{SessionID: created.SessionID, Message: "approve", IdempotencyKey: "second"}
	sent, err := m.Send(ctx, "phone", send)
	if err != nil {
		t.Fatal(err)
	}
	e := nextEvent(t, ch, ApprovalRequired)
	decide := DecisionRequest{e.ApprovalRef.ApprovalID, "approve", "third"}
	decision, err := m.Decide(ctx, "phone", decide)
	if err != nil {
		t.Fatal(err)
	}
	nextEvent(t, ch, TurnCompleted)
	m.Close()
	// Neither the original workspace nor a live session or pending approval
	// is needed to replay already committed receipts.
	if err = os.Rename(workspace, workspace+"-moved"); err != nil {
		t.Fatal(err)
	}
	m = NewManager(opts)
	defer m.Close()
	if replay, err := m.Create(ctx, "phone", create); err != nil || replay != created {
		t.Fatalf("create receipt mismatch: %v", err)
	}
	if replay, err := m.Send(ctx, "phone", send); err != nil || replay != sent {
		t.Fatalf("send receipt mismatch: %v", err)
	}
	if replay, err := m.Decide(ctx, "phone", decide); err != nil || replay != decision {
		t.Fatalf("decision receipt mismatch: %v", err)
	}
	create.Prompt = "changed"
	send.Message = "changed"
	decide.Decision = "reject"
	if _, err = m.Create(ctx, "phone", create); !errors.Is(err, ErrConflict) {
		t.Fatal("changed create", err)
	}
	if _, err = m.Send(ctx, "phone", send); !errors.Is(err, ErrConflict) {
		t.Fatal("changed send", err)
	}
	if _, err = m.Decide(ctx, "phone", decide); !errors.Is(err, ErrConflict) {
		t.Fatal("changed decision", err)
	}
	if launches.Load() != 1 || len(ch) != 0 {
		t.Fatal("duplicate external effect")
	}
}

func TestUncertainCreateCannotRetry(t *testing.T) {
	var launches atomic.Int32
	opts := Options{DataDir: t.TempDir(), Command: func(string) *exec.Cmd { launches.Add(1); return peer.Command("crash-at-init") }}
	req := CreateRequest{Provider: Codex, CWD: t.TempDir(), Prompt: "do once", IdempotencyKey: "key"}
	m := NewManager(opts)
	_, err := m.Create(t.Context(), "phone", req)
	m.Close()
	if !errors.Is(err, ErrUnavailable) {
		t.Fatal(err)
	}
	m = NewManager(opts)
	defer m.Close()
	if _, err = m.Create(t.Context(), "phone", req); !errors.Is(err, ErrConflict) || launches.Load() != 1 {
		t.Fatal("uncertain write repeated", err)
	}
}

func TestColdSessionReconnect(t *testing.T) {
	dir := t.TempDir()
	now := time.Now()
	home := t.TempDir()
	day := filepath.Join(home, "sessions", now.Format("2006/01/02"))
	if err := os.MkdirAll(day, 0700); err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(day, "rollout-2026-12-28T00-00-00-00000000-0000-4000-8000-000000000000.jsonl")
	if err := os.WriteFile(path, nil, 0600); err != nil {
		t.Fatal(err)
	}
	var m *Manager
	opts := Options{DataDir: dir, OrcaRunner: func(context.Context, string, ...string) ([]byte, error) { return nil, ErrUnavailable }, Discover: func() []AgentSession {
		if !m.mu.TryLock() {
			t.Error("discovery ran under manager lock")
		} else {
			m.mu.Unlock()
		}
		return recent(home, "", now)
	}}
	m = NewManager(opts)
	sessions, _ := m.Overview()
	m.Close()
	if len(sessions) != 1 {
		t.Fatal("missing rollout")
	}
	id := sessions[0].SessionID
	m = NewManager(opts)
	defer m.Close()
	if d, err := m.Session(id); err != nil || d.Session.Writable || d.Session.SessionID != id {
		t.Fatal("cold session", err)
	}
	m.Close()
	m = NewManager(opts)
	defer m.Close()
	if _, err := m.Send(t.Context(), "phone", SendRequest{SessionID: id, Message: "blocked", IdempotencyKey: "send"}); !errors.Is(err, ErrReadOnlySession) {
		t.Fatal("cold send", err)
	}
	m.discoveryMu.Lock()
	m.refreshAt = time.Now().Add(-time.Second)
	m.discoveryMu.Unlock()
	if err := os.Rename(path, path+".archived"); err != nil {
		t.Fatal(err)
	}
	if _, err := m.Session(id); !errors.Is(err, ErrSessionUnknown) {
		t.Fatal("stale entry", err)
	}
}

func TestCodexFileApprovalBinding(t *testing.T) {
	m := NewManager(Options{DataDir: t.TempDir()})
	defer m.Close()
	s := &managed{AgentSession: AgentSession{Provider: Codex, SessionID: "local", CWD: "C:/work", Status: "running"}, manager: m, remote: "thread", remoteTurn: "turn", turn: "local-turn", ctx: context.Background(), out: make(chan object, 16)}
	send := func(method string, params object, id string) *events.Event {
		t.Helper()
		params["threadId"] = "thread"
		if params["turnId"] == nil {
			params["turnId"] = "turn"
		}
		raw, err := json.Marshal(params)
		if err != nil {
			t.Fatal(err)
		}
		m.mu.Lock()
		defer m.mu.Unlock()
		return s.codex(packet{Method: method, ID: json.RawMessage(id), Params: raw})
	}
	request := func(item string) *events.Event {
		return send("item/fileChange/requestApproval", object{"itemId": item, "startedAtMs": 500, "reason": "Needs review"}, "17")
	}
	denied := func() {
		t.Helper()
		select {
		case msg := <-s.out:
			if string(msg["id"].(json.RawMessage)) != "17" || msg["result"].(object)["decision"] != "decline" {
				t.Fatal("not declined")
			}
		default:
			t.Fatal("missing decline")
		}
	}
	change := object{"kind": object{"type": "delete"}, "path": "C:/other/test.txt", "diff": "-old"}
	send("item/started", object{"item": object{"type": "fileChange", "id": "item", "status": "inProgress", "changes": []object{change}}}, "")
	if request("wrong-item") != nil {
		t.Fatal("cross-item approval")
	}
	denied()
	e := request("item")
	if e == nil {
		t.Fatal("missing approval")
	}
	a := m.pending[e.ApprovalRef.ApprovalID]
	if !strings.Contains(a.Detail, "delete C:/other/test.txt") || strings.Contains(a.Detail, "C:/work") || !strings.Contains(a.Summary, "delete") || !strings.Contains(s.messages[0].Text, "delete C:/other/test.txt") {
		t.Fatal(a.Approval)
	}
	send("item/fileChange/patchUpdated", object{"itemId": "item", "changes": []object{
		{"kind": object{"type": "add"}, "path": "C:/new", "diff": "+new"},
		{"kind": object{"type": "update", "move_path": "C:/moved"}, "path": "C:/old", "diff": "-old\n+new"},
	}}, "")
	denied()
	if _, err := m.Decide(t.Context(), "phone", DecisionRequest{a.ApprovalID, "approve", "old"}); !errors.Is(err, ErrApprovalClosed) {
		t.Fatal("stale card accepted", err)
	}
	e = request("item")
	if e == nil {
		t.Fatal("patch update lost")
	}
	detail := m.pending[e.ApprovalRef.ApprovalID].Detail
	if !strings.Contains(detail, "create C:/new") || !strings.Contains(detail, "edit C:/old and move to C:/moved") {
		t.Fatal(detail)
	}
	send("serverRequest/resolved", object{"requestId": 17}, "")
	for _, changes := range [][]object{
		nil, {}, {{"path": "C:/other"}}, {{"path": "", "kind": object{"type": "delete"}}},
		{change, {"path": "C:/bad\nfile", "kind": object{"type": "update"}}},
		{change, {"path": strings.Repeat("x", 8192), "kind": object{"type": "add"}}},
	} {
		send("item/started", object{"item": object{"type": "fileChange", "id": "bad", "status": "inProgress", "changes": changes}}, "")
		if request("bad") != nil {
			t.Fatal("incomplete approval card")
		}
		denied()
	}
	send("item/started", object{"turnId": "another", "item": object{"type": "fileChange", "id": "cross", "changes": []object{change}}}, "")
	if request("cross") != nil {
		t.Fatal("cross-turn approval")
	}
	denied()
}
