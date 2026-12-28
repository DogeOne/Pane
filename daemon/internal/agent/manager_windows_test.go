package agent

import (
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
	"unicode/utf8"

	"golang.org/x/sys/windows"
	"pane/daemon/internal/agent/testdata/peer"
	"pane/daemon/internal/crypto"
	"pane/daemon/internal/events"
)

func TestAgentPeer(t *testing.T) { peer.Run(t) }

func nextEvent(t *testing.T, ch <-chan events.Event, typ string) events.Event {
	t.Helper()
	select {
	case e := <-ch:
		if e.EventType != typ || e.Delivery != events.DirectOnly || !crypto.ValidID(e.DedupeKey) {
			t.Fatalf("bad event %+v", e)
		}
		return e
	case <-time.After(10 * time.Second):
		t.Fatalf("missing %s", typ)
	}
	return events.Event{}
}

func TestAntigravitySelectionBeforePrompt(t *testing.T) {
	for _, mode := range []string{"acp-config", "acp-reject", "acp-mismatch"} {
		t.Run(mode, func(t *testing.T) {
			ch := make(chan events.Event, 4)
			m := NewManager(Options{DataDir: t.TempDir(), Command: func(string) *exec.Cmd { return peer.Command(mode) }, OnEvent: func(e events.Event) { ch <- e }})
			defer m.Close()
			q := CreateRequest{Provider: Antigravity, Source: "direct", CWD: t.TempDir(), Model: "gemini-4-carbon", Effort: "low", Prompt: "first", IdempotencyKey: "create"}
			s, err := m.Create(t.Context(), "phone", q)
			if mode != "acp-config" {
				if !errors.Is(err, ErrUnavailable) || len(m.sessions) != 0 || len(ch) != 0 {
					t.Fatal("unconfirmed selection accepted", s, err)
				}
				return
			}
			if err != nil || s.Model != q.Model || s.Effort != q.Effort {
				t.Fatal(s, err)
			}
			nextEvent(t, ch, TurnCompleted)
		})
	}
}

func TestManagedStdio(t *testing.T) {
	for _, provider := range []string{Codex, Antigravity} {
		t.Run(provider, func(t *testing.T) {
			ctx := t.Context()
			dir, private := t.TempDir(), t.TempDir()
			ch := make(chan events.Event, 32)
			var calls atomic.Int32
			m := NewManager(Options{DataDir: private, Command: func(provider string) *exec.Cmd { calls.Add(1); return peer.Command(provider) }, OnEvent: func(e events.Event) { ch <- e }})
			defer m.Close()
			q := CreateRequest{Provider: provider, Title: "example", CWD: dir, Prompt: "race", IdempotencyKey: "first"}
			var wg sync.WaitGroup
			var starts [8]AgentSession
			for i := range starts {
				wg.Go(func() {
					s, err := m.Create(ctx, "phone", q)
					if err != nil {
						t.Errorf("create: %v", err)
					}
					starts[i] = s
				})
			}
			wg.Wait()
			s := starts[0]
			if calls.Load() != 1 || !s.Writable || s.CWD != dir {
				t.Fatalf("start: %+v", s)
			}
			for _, v := range starts {
				if v != s {
					t.Fatal("nonidentical create receipt")
				}
			}
			q.Prompt = "different"
			if _, err := m.Create(ctx, "phone", q); !errors.Is(err, ErrConflict) {
				t.Fatal(err)
			}
			e := nextEvent(t, ch, ApprovalRequired)
			detail, err := m.Session(s.SessionID)
			if err != nil || len(detail.PendingApprovals) != 1 || len(detail.Messages) < 2 || detail.Messages[1].Text != "hello world" || detail.Messages[1].Role != "assistant" {
				t.Fatal("streaming transcript", detail, err)
			}
			a := detail.PendingApprovals[0]
			if a.ExpiresAt.Sub(a.CreatedAt) != 5*time.Minute || e.ApprovalRef == nil || e.ApprovalRef.ApprovalID != a.ApprovalID || a.Detail == "" {
				t.Fatal("invalid approval")
			}
			var wins atomic.Int32
			for _, choice := range []string{"approve", "reject"} {
				wg.Go(func() {
					req := DecisionRequest{a.ApprovalID, choice, "decision"}
					got, err := m.Decide(ctx, choice, req)
					if err == nil {
						wins.Add(1)
						replay, err := m.Decide(ctx, choice, req)
						if err != nil || replay != got {
							t.Error("decision retry changed")
						}
					} else if !errors.Is(err, ErrApprovalClosed) {
						t.Error(err)
					}
				})
			}
			wg.Wait()
			if wins.Load() != 1 {
				t.Fatal("approval not atomic")
			}
			nextEvent(t, ch, TurnCompleted)
			for _, text := range []string{"permissions", "reject", "wait", "cancel-pending", "fail", "crash"} {
				req := SendRequest{SessionID: s.SessionID, Message: text, IdempotencyKey: "send-" + text}
				got, err := m.Send(ctx, "phone", req)
				if err != nil {
					t.Fatal(err)
				}
				if again, err := m.Send(ctx, "phone", req); err != nil || again != got {
					t.Fatal("send retry changed")
				}
				switch text {
				case "permissions", "reject":
					e = nextEvent(t, ch, ApprovalRequired)
					decision := "approve"
					if text == "reject" {
						decision = "reject"
					}
					if _, err = m.Decide(ctx, "phone", DecisionRequest{e.ApprovalRef.ApprovalID, decision, "choice-" + text}); err != nil {
						t.Fatal(err)
					}
				case "cancel-pending":
					e = nextEvent(t, ch, ApprovalRequired)
					if _, err = m.Interrupt(ctx, s.SessionID); err != nil {
						t.Fatal(err)
					}
					if _, err = m.Decide(ctx, "phone", DecisionRequest{e.ApprovalRef.ApprovalID, "approve", "late"}); !errors.Is(err, ErrApprovalClosed) {
						t.Fatal(err)
					}
				case "wait":
					if _, err = m.Interrupt(ctx, s.SessionID); err != nil {
						t.Fatal(err)
					}
				case "fail", "crash":
					nextEvent(t, ch, TurnFailed)
					continue
				}
				nextEvent(t, ch, TurnCompleted)
			}
			detail, err = m.Session(s.SessionID)
			if err != nil || detail.Session.Writable || detail.Session.Status != "failed" {
				t.Fatal("expected failed session", err)
			}
			users := 0
			for _, message := range detail.Messages {
				if message.Role == "user" {
					users++
				}
				if strings.Contains(message.Text, "PRIVATE_TOKEN") {
					t.Fatal("provider error escaped")
				}
			}
			if users != 7 {
				t.Fatalf("duplicate sends: %d", users)
			}
		})
	}
}

func TestApprovalExpiry(t *testing.T) {
	for _, provider := range []string{Codex, Antigravity} {
		t.Run(provider, func(t *testing.T) {
			ch := make(chan events.Event, 8)
			m := NewManager(Options{DataDir: t.TempDir(), Command: peer.Command, ApprovalTTL: 25 * time.Millisecond, OnEvent: func(e events.Event) { ch <- e }})
			defer m.Close()
			s, err := m.Create(t.Context(), "phone", CreateRequest{Provider: provider, CWD: t.TempDir(), Prompt: "reject", IdempotencyKey: "key"})
			if err != nil {
				t.Fatal(err)
			}
			event := nextEvent(t, ch, ApprovalRequired)
			until, err := crypto.ParseUTC(event.ApprovalRef.ExpiresAt)
			if err != nil {
				t.Fatal(err)
			}
			time.Sleep(time.Until(until) + time.Millisecond)
			if _, pending, _ := m.CheckApproval(t.Context(), provider, *event.ApprovalRef); pending {
				t.Fatal("expired approval live")
			}
			if _, err = m.Decide(t.Context(), "phone", DecisionRequest{event.ApprovalRef.ApprovalID, "approve", "key2"}); !errors.Is(err, ErrApprovalClosed) {
				t.Fatal(err)
			}
			nextEvent(t, ch, TurnCompleted)
			d, _ := m.Session(s.SessionID)
			if len(d.PendingApprovals) != 0 || d.Session.Status != "idle" {
				t.Fatal("expired approval retained")
			}
		})
	}
}

func TestTreeCloseAndAdmission(t *testing.T) {
	dir, private := t.TempDir(), t.TempDir()
	m := NewManager(Options{DataDir: private, Command: func(string) *exec.Cmd { return peer.Command("tree") }})
	defer m.Close()
	q := CreateRequest{Provider: Codex, CWD: dir, IdempotencyKey: "tree", Prompt: "wait"}
	if _, err := m.Create(t.Context(), "phone", q); err != nil {
		t.Fatal(err)
	}
	data, err := os.ReadFile(filepath.Join(dir, "pids"))
	if err != nil {
		t.Fatal(err)
	}
	var pids [2]uint32
	if _, err = fmt.Sscan(string(data), &pids[0], &pids[1]); err != nil {
		t.Fatal(err)
	}
	var hs []windows.Handle
	for _, pid := range pids {
		h, err := windows.OpenProcess(windows.SYNCHRONIZE, false, pid)
		if err != nil {
			t.Fatal(err)
		}
		defer windows.CloseHandle(h)
		hs = append(hs, h)
	}
	m.Close()
	for _, h := range hs {
		if status, err := windows.WaitForSingleObject(h, 0); err != nil || status != windows.WAIT_OBJECT_0 {
			t.Fatal("process survived Close")
		}
	}
	if _, err = m.Create(t.Context(), "phone", q); err == nil {
		t.Fatal("accepted after close")
	}
}

func TestWorkspaceAdmission(t *testing.T) {
	private := t.TempDir()
	// Initialize the ledger before populating the private tree. The store
	// can only secure a new directory while it is empty.
	m := NewManager(Options{DataDir: private, Command: func(string) *exec.Cmd { t.Fatal("unexpected process"); return nil }})
	defer m.Close()
	nested := filepath.Join(private, "nested")
	if err := os.Mkdir(nested, 0700); err != nil {
		t.Fatal(err)
	}
	for _, dir := range []string{"relative", `\\host\share`, `\\?\C:\Windows`, private, nested, strings.ToUpper(nested), filepath.Join(nested, "absent"), os.Args[0]} {
		if _, err := m.Create(t.Context(), "phone", CreateRequest{Provider: Codex, CWD: dir, IdempotencyKey: "cwd"}); !errors.Is(err, crypto.ErrWire) {
			t.Fatal(dir, err)
		}
	}
	m.mu.Lock()
	m.active = maxSessions
	m.mu.Unlock()
	if _, err := m.Create(t.Context(), "phone", CreateRequest{Provider: Codex, CWD: t.TempDir(), IdempotencyKey: "full"}); !errors.Is(err, ErrCapacity) {
		t.Fatal(err)
	}
}

func TestCancelHandshake(t *testing.T) {
	started := make(chan struct{})
	m := NewManager(Options{DataDir: t.TempDir(), Command: func(string) *exec.Cmd { close(started); return peer.Command("hang") }})
	defer m.Close()
	dir := t.TempDir()
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	done := make(chan error, 1)
	go func() {
		_, err := m.Create(ctx, "phone", CreateRequest{Provider: Codex, CWD: dir, IdempotencyKey: "cancel"})
		done <- err
	}()
	select {
	case <-started:
		cancel()
	case <-time.After(5 * time.Second):
		t.Fatal("startup not reached")
	}
	select {
	case err := <-done:
		if !errors.Is(err, ErrUnavailable) {
			t.Fatal(err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("startup hung")
	}
}

func TestTranscriptBounds(t *testing.T) {
	s := &managed{}
	for range 210 {
		s.message("user", "hello", "", false)
	}
	if len(s.messages) != 200 {
		t.Fatal(len(s.messages))
	}
	s.message("assistant", strings.Repeat("好", maxText), "a", true)
	if len(s.messages) != 1 || s.bytes > maxText || !utf8.ValidString(s.messages[0].Text) {
		t.Fatal("bad truncation")
	}
	s.message("assistant", "final", "a", false)
	if len(s.messages) != 1 || s.messages[0].Text != "final" || s.bytes != 5 {
		t.Fatal("final item duplicated")
	}
}

func TestDiscoveryAndRemote(t *testing.T) {
	now := time.Now()
	root, agy := t.TempDir(), t.TempDir()
	day := filepath.Join(root, "sessions", now.Format("2006/01/02"))
	if err := os.MkdirAll(day, 0700); err != nil {
		t.Fatal(err)
	}
	const id = "00000000-0000-4000-8000-000000000000"
	for _, path := range []string{filepath.Join(day, "rollout-2026-01-01T00-00-00-"+id+".jsonl"), filepath.Join(agy, id+".db"), filepath.Join(agy, "ignored.txt")} {
		if err := os.WriteFile(path, []byte("PRIVATE_TOKEN"), 0600); err != nil {
			t.Fatal(err)
		}
	}
	list := recent(root, agy, now)
	if len(list) != 2 || list[0].Provider == list[1].Provider || strings.Contains(fmt.Sprint(list), "PRIVATE_TOKEN") {
		t.Fatal(list)
	}
	for _, s := range list {
		if s.Writable || s.Source != "cli_discovered" || !crypto.ValidID(s.SessionID) {
			t.Fatal(s)
		}
	}
	r := remoteInfo(true, []string{"192.168.1.5"}, func(p int) bool { return p == 47989 })
	if !r.SunshineInstalled || !r.SunshineRunning || r.SunshinePort != 47989 || r.MoonlightURI != "moonlight://192.168.1.5" {
		t.Fatal(r)
	}
	r = remoteInfo(false, nil, func(int) bool { return false })
	if r.SunshineRunning || r.SunshinePort != 47984 || r.HostAddress != "" || r.MoonlightURI != "" {
		t.Fatal(r)
	}
}
