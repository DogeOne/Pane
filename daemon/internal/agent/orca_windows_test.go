package agent

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"pane/daemon/internal/crypto"
)

func TestOrcaBridge(t *testing.T) {
	ctx := t.Context()
	root, private := t.TempDir(), t.TempDir()
	var mu sync.Mutex
	var sends, launches [][]string
	var models, checks atomic.Int32
	ready := make(chan struct{})
	runner := func(ctx context.Context, bin string, args ...string) ([]byte, error) {
		if bin != "fake.exe" || args[len(args)-1] != "--json" || !strings.Contains(strings.Join(args, " "), "--environment local") || slices.Contains(args, "--focus") {
			t.Errorf("unsafe command %s %q", bin, args)
		}
		var result object
		switch strings.Join(args[:2], " ") {
		case "status --environment":
			checks.Add(1)
			result = object{"app": object{"running": true}}
		case "worktree list":
			result = object{"worktrees": []object{{"id": "repo::test", "path": root, "displayName": "Task", "git": object{"branch": "refs/heads/master"}, "lastActivityAt": 1750000000123}}}
		case "agent installed":
			result = object{"agents": []object{{"id": "dsh", "name": "DeepSeek", "default": true}, {"id": "codex", "name": "Codex"}, {"id": "--flag"}}}
		case "agent models":
			models.Add(1)
			select {
			case <-ready:
			case <-ctx.Done():
				return nil, ctx.Err()
			}
			result = object{"models": []object{{"id": "provider/test", "label": "Test", "isDefault": true, "efforts": []any{object{"value": "high"}, "low"}, "defaultEffort": "high"}}}
		case "agent list":
			result = object{"agents": []object{
				{"orcaSessionId": "abc-1", "kind": "chat", "agent": "dsh", "worktreeId": "repo::test", "workspace": "Task", "repo": "Pane", "title": "Notes", "state": "working", "lastAssistantMessage": "latest", "updatedAt": 1750000000123},
				{"orcaSessionId": "terminal", "kind": "terminal", "agent": "codex", "state": "waiting"},
				{"orcaSessionId": "bad/id", "kind": "chat", "agent": "codex"},
			}}
		case "agent read":
			if !slices.Equal(args, []string{"agent", "read", "orca_session_id:abc-1", "--environment", "local", "--limit", "100", "--json"}) {
				t.Error(args)
			}
			result = object{"orcaSessionId": "abc-1", "kind": "chat", "state": "done", "entries": []object{
				{"kind": "message", "role": "user", "text": "hello"},
				{"kind": "thinking", "text": "plan"},
				{"kind": "tool", "name": "shell", "state": "completed"},
				{"kind": "message", "role": "assistant", "text": "answer"},
			}}
		case "agent send":
			mu.Lock()
			sends = append(sends, args)
			mu.Unlock()
			if slices.Contains(args, "fresh") {
				return []byte(`{"ok":false,"error":{"code":"retry_not_replayable","data":{"reason":"receipt_absent","effectsApplied":false}}}`), io.EOF
			}
			if slices.Contains(args, "timeout") {
				return nil, context.DeadlineExceeded
			}
			result = object{"accepted": true}
		case "agent launch":
			mu.Lock()
			launches = append(launches, args)
			mu.Unlock()
			result = object{"launch": object{"outcome": object{"kind": "structured", "handle": "orca_session_id:new"}}}
		default:
			t.Errorf("unexpected argv %v", args)
		}
		return json.Marshal(object{"ok": true, "result": result})
	}
	opts := Options{DataDir: private, OrcaBin: "fake.exe", OrcaRunner: runner, Discover: func() []AgentSession { return nil }, Shares: func() []WorkspaceInfo {
		return []WorkspaceInfo{{WorkspaceID: "share_x", Path: strings.ToUpper(root), Source: "share"}}
	}}
	m := NewManager(opts)
	defer m.Close()
	before := time.Now()
	d := m.Dashboard(ctx)
	if time.Since(before) > time.Second || len(d.Sessions) != 2 || !d.OrcaAvailable || len(d.Workspaces) != 1 || len(d.Providers) != 3 {
		t.Fatal(d)
	}
	close(ready)
	w := d.Workspaces[0]
	if w.Name != "Task" || w.Branch != "master" || w.Repo != "Pane" || w.Source != "orca" || !crypto.ValidID(w.WorkspaceID) || w.LastActivityAt == "" {
		t.Fatal(w)
	}
	chat := d.Sessions[0]
	if !chat.CanSendNow || !chat.Writable || chat.SessionID != "orca_abc-1" || chat.CWD != root || chat.WorkspaceID != w.WorkspaceID || chat.LastPreview != "latest" || d.Sessions[1].Writable || d.Sessions[1].Source != "orca_terminal" {
		t.Fatal(d.Sessions)
	}
	for deadline := time.Now().Add(time.Second); len(d.Providers[0].Models) == 0 || len(d.Providers[1].Models) == 0; {
		if time.Now().After(deadline) {
			t.Fatal("model catalog timeout")
		}
		time.Sleep(time.Millisecond)
		d = m.Dashboard(ctx)
	}
	p := d.Providers[0]
	if !p.DefaultProvider || !slices.Equal(p.Models[0].Efforts, []string{"high", "low"}) || p.Models[0].DefaultEffort != "high" || !slices.Equal(d.Providers[1].Sources, []string{"direct", "orca"}) || checks.Load() != 1 || models.Load() != 2 {
		t.Fatal(d.Providers)
	}
	detail, err := m.Session(chat.SessionID)
	if err != nil || len(detail.Messages) != 4 || detail.Messages[1].Kind != "thinking" || detail.Messages[2].Title != "shell" || detail.Session.Status != "done" || detail.Session.LastPreview != "answer" {
		t.Fatal(detail, err)
	}
	again, err := m.Session(chat.SessionID)
	if err != nil || !slices.Equal(again.Messages, detail.Messages) {
		t.Fatal(again, err)
	}

	send := SendRequest{SessionID: chat.SessionID, Message: "steer this", IdempotencyKey: "send", Now: true}
	for range 2 {
		if s, err := m.Send(ctx, "phone", send); err != nil || s.LastPreview != send.Message {
			t.Fatal(s, err)
		}
	}
	if len(sends) != 1 || !slices.Equal(sends[0], []string{"agent", "send", "orca_session_id:abc-1", "steer this", "--now", "--retry-request", "send", "--environment", "local", "--json"}) {
		t.Fatal(sends)
	}
	send.Now = false
	if _, err = m.Send(ctx, "phone", send); !errors.Is(err, ErrConflict) {
		t.Fatal(err)
	}
	send.IdempotencyKey, send.Message = "fresh", "--focus"
	for range 2 {
		if _, err = m.Send(ctx, "phone", send); err != nil {
			t.Fatal(err)
		}
	}
	if len(sends) != 3 || !slices.Contains(sends[2], "--text=--focus") || slices.Contains(sends[2], "--retry-request") {
		t.Fatal(sends)
	}
	send.IdempotencyKey = "timeout"
	if _, err = m.Send(ctx, "phone", send); !errors.Is(err, ErrUnavailable) || len(sends) != 4 {
		t.Fatal(err, sends)
	}
	send.SessionID, send.IdempotencyKey = "orca_terminal", "terminal"
	if _, err = m.Send(ctx, "phone", send); !errors.Is(err, ErrReadOnlySession) {
		t.Fatal(err)
	}

	q := CreateRequest{Provider: "dsh", Source: "orca", WorkspaceID: w.WorkspaceID, Model: "provider/test", Effort: "high", Prompt: "do it", IdempotencyKey: "launch"}
	for range 2 {
		s, err := m.Create(ctx, "phone", q)
		if err != nil || s.SessionID != "orca_new" || s.Source != "orca_chat" || !s.Writable || s.Model != q.Model || s.Branch != "master" {
			t.Fatal(s, err)
		}
	}
	if len(launches) != 1 || !slices.Equal(launches[0], []string{"agent", "launch", "--environment", "local", "--agent", "dsh", "--worktree", "id:repo::test", "--surface", "chat", "--model", "provider/test", "--effort", "high", "--prompt", "do it", "--json"}) {
		t.Fatal(launches)
	}
	m.Close()
	m = NewManager(opts)
	defer m.Close()
	if _, err = m.Create(ctx, "phone", q); err != nil || len(launches) != 1 || checks.Load() != 1 {
		t.Fatal("lost durable receipt", err)
	}
	for _, modify := range []func(*CreateRequest){
		func(q *CreateRequest) { q.Provider = "missing" }, func(q *CreateRequest) { q.Provider = "--flag" }, func(q *CreateRequest) { q.Effort = "--now" },
		func(q *CreateRequest) { q.Model = "foo --focus" }, func(q *CreateRequest) { q.WorkspaceID = "other" }, func(q *CreateRequest) { q.PermissionMode = "danger-full-access" },
	} {
		bad := q
		modify(&bad)
		bad.IdempotencyKey = "bad"
		if _, err = m.Create(ctx, "phone", bad); !errors.Is(err, crypto.ErrWire) {
			t.Fatal(bad, err)
		}
	}
}

func TestOrcaSelectionSurvivesRefresh(t *testing.T) {
	var lists atomic.Int32
	run := func(ctx context.Context, bin string, args ...string) ([]byte, error) {
		switch strings.Join(args[:2], " ") {
		case "agent installed":
			return []byte(`{"ok":true,"result":{"agents":[{"id":"codex"}]}}`), nil
		case "agent launch":
			return []byte(`{"ok":true,"result":{"orcaSessionId":"selected"}}`), nil
		case "agent list":
			n := lists.Add(1)
			if n == 1 {
				return []byte(`{"ok":true,"result":{"agents":[]}}`), nil
			}
			row := object{"orcaSessionId": "selected", "agent": "codex", "kind": "chat", "title": "Updated"}
			if n == 4 {
				row["model"] = "changed"
			}
			if n == 5 {
				row["effort"] = "low"
			}
			return json.Marshal(object{"ok": true, "result": object{"agents": []object{row, {"orcaSessionId": "other", "agent": "codex", "kind": "chat"}}}})
		default:
			return []byte(`{"ok":true,"result":{}}`), nil
		}
	}
	m := NewManager(Options{DataDir: t.TempDir(), OrcaRunner: run, Discover: func() []AgentSession { return nil }})
	defer m.Close()
	ctx := t.Context()
	q := CreateRequest{Source: "orca", Provider: Codex, CWD: t.TempDir(), Model: "example", Effort: "high", IdempotencyKey: "launch"}
	s, err := m.Create(ctx, "phone", q)
	if err != nil {
		t.Fatal(err)
	}
	refresh := func(model, effort string) {
		// Expire both timestamps so view waits for the new inventory.
		m.orca.mu.Lock()
		m.orca.next, m.orca.check = time.Time{}, time.Time{}
		m.orca.mu.Unlock()
		view := m.orca.view(ctx)
		if len(view.sessions) != 2 {
			t.Fatal(view.sessions)
		}
		got, other := view.sessions[0], view.sessions[1]
		if got.SessionID != s.SessionID || got.Title != "Updated" || got.Model != model || got.Effort != effort || other.Model != "" || other.Effort != "" {
			t.Fatal(view.sessions)
		}
	}
	send := func(key, model, effort string) {
		got, err := m.Send(ctx, "phone", SendRequest{SessionID: s.SessionID, Message: "test", IdempotencyKey: key})
		if err != nil || got.Model != model || got.Effort != effort {
			t.Fatal(got, err)
		}
	}
	refresh("example", "high")
	send("send", "example", "high")
	refresh("changed", "high")
	send("send2", "changed", "low")
	refresh("changed", "low")
}

func TestOrcaUnavailable(t *testing.T) {
	var n atomic.Int32
	m := NewManager(Options{OrcaRunner: func(context.Context, string, ...string) ([]byte, error) { n.Add(1); return nil, io.EOF }, Discover: func() []AgentSession { return nil }})
	defer m.Close()
	for range 3 {
		d := m.Dashboard(t.Context())
		if d.OrcaAvailable || len(d.Providers) != 2 || d.Providers[0].Models == nil || d.Workspaces == nil || len(d.Sessions) != 0 || n.Load() != 1 {
			t.Fatal(d, n.Load())
		}
	}
}
