package agent

import (
	"encoding/json"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"strconv"
	"strings"
	"testing"
	"time"
	"unicode/utf8"

	"pane/daemon/internal/agent/testdata/peer"
	"pane/daemon/internal/events"
)

func TestHistoryRetentionAndLinkedWorktree(t *testing.T) {
	dir, root := t.TempDir(), t.TempDir()
	if err := os.WriteFile(filepath.Join(root, ".git"), []byte("gitdir: metadata\n"), 0600); err != nil {
		t.Fatal(err)
	}
	if err := os.Mkdir(filepath.Join(root, "metadata"), 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(root, "metadata", "HEAD"), []byte("ref: refs/heads/feature/work\n"), 0600); err != nil {
		t.Fatal(err)
	}
	if got := gitBranch(root); got != "feature/work" {
		t.Fatal(got)
	}
	m := NewManager(Options{DataDir: dir})
	defer m.Close()
	for i := range historyLimit + 2 {
		s := AgentSession{SessionID: strconv.Itoa(i), Provider: Antigravity, Source: "pane_managed", CWD: root, UpdatedAt: time.Unix(int64(i), 0)}
		if err := m.history.save(snapshot{Session: s, RemoteThreadID: "acp"}); err != nil {
			t.Fatal(err)
		}
	}
	var count int
	if err := m.history.db.QueryRow("SELECT COUNT(*) FROM sessions").Scan(&count); err != nil || count != historyLimit {
		t.Fatal(count, err)
	}
	m.Close()
	m = NewManager(Options{DataDir: dir, Discover: func() []AgentSession { return nil }})
	defer m.Close()
	if _, err := m.Session("1"); !errors.Is(err, ErrSessionUnknown) {
		t.Fatal(err)
	}
	if d, err := m.Session("2"); err != nil || d.Session.Writable || d.Session.Resumable {
		t.Fatal(d, err)
	}
}

func TestFirstSendAfterEmptyCodexRestart(t *testing.T) {
	dir := t.TempDir()
	ch := make(chan events.Event, 2)
	open := func(mode string) *Manager {
		m := NewManager(Options{DataDir: dir, Command: func(string) *exec.Cmd { return peer.Command(mode) }, OnEvent: func(e events.Event) { ch <- e }})
		t.Cleanup(m.Close)
		return m
	}
	m := open("empty")
	s, err := m.Create(t.Context(), "phone", CreateRequest{Provider: Codex, CWD: t.TempDir(), IdempotencyKey: "empty"})
	if err != nil {
		t.Fatal(err)
	}
	m.Close()

	// The peer rejects resume for the draft ID just as Codex does before
	// the first turn has materialized a rollout.
	m = open("first-turn")
	prior := m.sessions[s.SessionID]
	if prior == nil || !prior.Resumable || prior.remote != "unmaterialized" || len(prior.messages) != 0 {
		t.Fatal("missing empty session")
	}
	stale := prior.snapshot()
	q := SendRequest{SessionID: s.SessionID, Message: "first", IdempotencyKey: "send"}
	sent, err := m.Send(t.Context(), "phone", q)
	if err != nil || sent.SessionID != s.SessionID || !sent.Writable {
		t.Fatal(sent, err)
	}
	nextEvent(t, ch, TurnCompleted)
	if err = m.history.save(stale); err != nil {
		t.Fatal(err)
	}
	var saved snapshot
	var raw []byte
	if err = m.history.db.QueryRow("SELECT snapshot FROM sessions WHERE session_id=?", s.SessionID).Scan(&raw); err != nil || json.Unmarshal(raw, &saved) != nil || saved.RemoteThreadID != "thread" {
		t.Fatal("replacement thread not durable", saved, err)
	}
	m.Close()
	m = open("codex")
	after, err := m.Session(s.SessionID)
	if err != nil || !after.Session.Resumable || len(after.Messages) != 2 || after.Messages[0].Text != "first" || m.sessions[s.SessionID].remote != "thread" {
		t.Fatal(after, err)
	}
}

func TestPersistentCodex(t *testing.T) {
	ctx := t.Context()
	root, dir := t.TempDir(), t.TempDir()
	if err := os.Mkdir(filepath.Join(root, ".git"), 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(root, ".git", "HEAD"), []byte("ref: refs/heads/test/branch\n"), 0600); err != nil {
		t.Fatal(err)
	}
	ch := make(chan events.Event, 8)
	start := func(mode string) *Manager {
		m := NewManager(Options{DataDir: dir, Command: func(string) *exec.Cmd { return peer.Command(mode) }, Shares: func() []WorkspaceInfo {
			return []WorkspaceInfo{{WorkspaceID: "share_root", Name: "Root", Repo: "Repo", Source: "share", Path: root}}
		}, OnEvent: func(e events.Event) { ch <- e }})
		t.Cleanup(m.Close)
		return m
	}
	m := start("custom")
	q := CreateRequest{Provider: Codex, Source: "direct", WorkspaceID: "share_root", PermissionMode: "workspace-write", Model: "test-model", Effort: "high", Prompt: "first", IdempotencyKey: "create"}
	s, err := m.Create(ctx, "phone", q)
	if err != nil || !s.CanInterrupt || s.Branch != "test/branch" || s.CWD != root {
		t.Fatal(s, err)
	}
	nextEvent(t, ch, TurnCompleted)
	old, err := m.Session(s.SessionID)
	if err != nil || old.Session.CanInterrupt || len(old.Messages) != 2 || old.Session.LastPreview != "hello world" {
		t.Fatal(old, err)
	}
	var mode string
	if err = m.history.db.QueryRow("PRAGMA journal_mode").Scan(&mode); err != nil || mode != "wal" {
		t.Fatal(mode, err)
	}
	m.Close()

	m = start("resume-error")
	prior, err := m.Session(s.SessionID)
	if err != nil || prior.Session.Writable || !prior.Session.Resumable || prior.Session.Status != "stopped" || prior.Session.Model != q.Model || prior.Session.Effort != q.Effort || prior.Session.WorkspaceName != "Root" || prior.Session.RepoName != "Repo" || prior.Session.Branch != s.Branch || prior.Session.PermissionMode != q.PermissionMode || !reflect.DeepEqual(old.Messages, prior.Messages) {
		t.Fatal(prior, err)
	}
	send := SendRequest{SessionID: s.SessionID, Message: "second", IdempotencyKey: "broken"}
	if _, err = m.Send(ctx, "phone", send); !errors.Is(err, ErrUnavailable) {
		t.Fatal(err)
	}
	if current, err := m.Session(s.SessionID); err != nil || !reflect.DeepEqual(prior, current) {
		t.Fatal("failed resume changed history", current, err)
	}
	m.Close()

	m = start("resume")
	send.IdempotencyKey = "resumed"
	resumed, err := m.Send(ctx, "phone", send)
	if err != nil || !resumed.Writable || !resumed.CanInterrupt || resumed.Resumable || resumed.SessionID != s.SessionID {
		t.Fatal(resumed, err)
	}
	nextEvent(t, ch, TurnCompleted)
	if again, err := m.Send(ctx, "phone", send); err != nil || again != resumed {
		t.Fatal("resume replay", again, err)
	}
	m.Close()
	m = start("readonly")
	after, err := m.Session(s.SessionID)
	if err != nil || len(after.Messages) != 4 || after.Messages[2].Text != "second" || !reflect.DeepEqual(after.Messages[:2], old.Messages) {
		t.Fatal(after, err)
	}
	q.IdempotencyKey = "ro"
	q.PermissionMode = "read-only"
	if _, err = m.Create(ctx, "phone", q); err != nil {
		t.Fatal(err)
	}
	nextEvent(t, ch, TurnCompleted)
}

func TestProviderBlocks(t *testing.T) {
	m := NewManager(Options{})
	defer m.Close()
	s := &managed{manager: m, remote: "remote", turn: "turn", remoteTurn: "turn"}
	send := func(method string, params object) {
		params["threadId"] = "remote"
		params["turnId"] = "turn"
		data, _ := json.Marshal(params)
		s.codex(packet{Method: method, Params: data})
	}
	send("item/reasoning/summaryTextDelta", object{"itemId": "r", "delta": "review"})
	send("item/reasoning/summaryTextDelta", object{"itemId": "r", "delta": " changes"})
	send("item/started", object{"item": object{"type": "commandExecution", "id": "cmd", "command": "git diff"}})
	if s.messages[1].Status != "running" {
		t.Fatal(s.messages)
	}
	send("item/commandExecution/outputDelta", object{"itemId": "cmd", "delta": "partial"})
	send("item/completed", object{"item": object{"type": "commandExecution", "id": "cmd", "exitCode": 1, "aggregatedOutput": "error"}})
	send("item/completed", object{"item": object{"type": "fileChange", "id": "file", "changes": []object{{"path": "hello.txt", "kind": object{"type": "update"}, "diff": "@@ -1 +1 @@\n-before\n+after"}}}})
	send("item/completed", object{"item": object{"type": "mcpToolCall", "id": "mcp", "tool": "search", "status": "completed"}})
	if len(s.messages) != 4 {
		t.Fatal(s.messages)
	}
	r, c, d, tool := s.messages[0], s.messages[1], s.messages[2], s.messages[3]
	if r.Kind != "thinking" || r.Role != "thinking" || r.Text != "review changes" || c.Title != "git diff" || c.Status != "failed" || c.Text != "error" || d.Kind != "diff" || d.Status != "completed" || !strings.Contains(d.Title, "hello.txt") || !strings.Contains(d.Diff, "-before\n+after") || tool.Title != "search" || tool.Kind != "tool" || tool.Status != "completed" {
		t.Fatal(s.messages)
	}
	acp := func(u object) {
		data, _ := json.Marshal(object{"sessionId": "remote", "update": u})
		s.acp(packet{Method: "session/update", Params: data})
	}
	acp(object{"sessionUpdate": "agent_thought_chunk", "content": object{"type": "text", "text": "review"}})
	acp(object{"sessionUpdate": "tool_call", "toolCallId": "acp", "title": "Update"})
	acp(object{"sessionUpdate": "tool_call_update", "toolCallId": "acp", "status": "completed", "content": []object{{"type": "diff", "path": "a", "oldText": "before", "newText": "after"}}})
	if len(s.messages) != 6 || s.messages[4].Role != "thinking" || s.messages[5].Kind != "diff" || !strings.Contains(s.messages[5].Diff, "+after") || s.messages[5].Status != "completed" {
		t.Fatal(s.messages)
	}
	s.message("assistant", strings.Repeat("好", 300), "", false)
	if utf8.RuneCountInString(s.LastPreview) != 240 {
		t.Fatal(s.LastPreview)
	}
}
