package server

import (
	"bytes"
	"context"
	"encoding/json/v2"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"golang.org/x/sys/windows"
	"pane/daemon/internal/admin"
	"pane/daemon/internal/agent"
	"pane/daemon/internal/agent/testdata/peer"
	"pane/daemon/internal/crypto"
	"pane/daemon/internal/events"
	"pane/daemon/internal/files"
	"pane/daemon/internal/idempotency"
)

func TestAgentPeer(t *testing.T) { peer.Run(t) }

func TestAgentCenterHTTP2(t *testing.T) {
	for _, provider := range []string{agent.Codex, agent.Antigravity} {
		t.Run(provider, func(t *testing.T) { agentCenter(t, provider) })
	}
}

func TestExpiredAgentApprovalHTTP2(t *testing.T) {
	home, private := t.TempDir(), t.TempDir()
	t.Setenv("USERPROFILE", home)
	s, err := Start(Config{
		DataDir: private, PairAddr: "127.0.0.1:0", MTLSAddr: "127.0.0.1:0", DisableMDNS: true,
		OrcaRunner:   func(context.Context, string, ...string) ([]byte, error) { return nil, io.EOF },
		AgentRunner:  func(context.Context, string, ...string) ([]byte, error) { return nil, io.EOF },
		AgentCommand: peer.Command, AgentApprovalTTL: 50 * time.Millisecond,
		AgentDiscover: func() []agent.AgentSession { return nil },
	})
	must(t, err)
	defer func() { must(t, s.Close()) }()
	a, err := admin.Dial(private)
	must(t, err)
	defer a.Close()
	key, err := crypto.NewIdentity()
	must(t, err)
	pin, secret := pairPhone(t, s, a, "phone", key, "")
	clear(secret)
	p := connect(t, s.businessListener, key, pin)
	empty, _ := p.do("GET", "/v1/agents/overview", nil, nil, 200)
	if !bytes.Contains(empty, []byte(`"sessions":[]`)) || !bytes.Contains(empty, []byte(`"pendingApprovals":[]`)) {
		t.Fatal("missing empty overview arrays")
	}
	var created agent.AgentSession
	p.raw("POST", "agents/session/create", agent.CreateRequest{Provider: agent.Antigravity, Prompt: "reject", IdempotencyKey: "expired"}, &created, 200)
	if created.CWD != home {
		t.Fatal("missing user profile fallback")
	}
	feed, err := s.feed("phone")
	must(t, err)
	// Inspect the committed reference even on a slow machine where the
	// approval already expired before the HTTP response could be read.
	var ref idempotency.ApprovalTarget
	check := func(_ context.Context, _ string, target idempotency.ApprovalTarget) (idempotency.ApprovalTarget, bool, error) {
		ref = target
		return target, false, nil
	}
	deadline := time.Now().Add(10 * time.Second)
	for {
		b, err := feed.CatchUp(t.Context(), 0, check)
		must(t, err)
		if b.LatestSeq == 2 {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("expired request was not automatically rejected")
		}
		time.Sleep(10 * time.Millisecond)
	}
	if ref.ApprovalID == "" {
		t.Fatal("missing approval reference")
	}
	p.raw("POST", "agents/approval/decide", agent.DecisionRequest{ApprovalID: ref.ApprovalID, Decision: "approve", IdempotencyKey: "late"}, nil, 409)
	var n events.Notification
	p.call("events/catch-up", events.CatchUpRequest{Kind: "catch_up"}, &n)
	if n.Seq != 2 || n.EventType != events.Completed {
		t.Fatal("expired alert delivered")
	}
}

func agentCenter(t *testing.T, provider string) {
	root, private := t.TempDir(), t.TempDir()
	var launches, orcaCalls atomic.Int32
	s, err := Start(Config{DataDir: private, PairAddr: "127.0.0.1:0", MTLSAddr: "127.0.0.1:0", DisableMDNS: true,
		OrcaRunner:  func(context.Context, string, ...string) ([]byte, error) { orcaCalls.Add(1); return nil, io.EOF },
		AgentRunner: func(context.Context, string, ...string) ([]byte, error) { return nil, io.EOF },
		AgentCommand: func(p string) *exec.Cmd {
			launches.Add(1)
			if p == agent.Codex {
				return peer.Command("tree")
			}
			return peer.Command(p)
		},
		AgentDiscover: func() []agent.AgentSession {
			return []agent.AgentSession{{Provider: provider, SessionID: "archive", Title: "Read only"}}
		},
	})
	must(t, err)
	defer func() { must(t, s.Close()) }()
	a, err := admin.Dial(private)
	must(t, err)
	defer a.Close()
	must(t, a.Call(t.Context(), "share/add", admin.Share{ID: "work", Path: root, Permissions: files.Permissions{Browse: true}}, nil))
	pair := func(id string) (*crypto.Identity, string) {
		key, err := crypto.NewIdentity()
		must(t, err)
		pin, secret := pairPhone(t, s, a, id, key, "")
		clear(secret)
		return key, pin
	}
	phone, pin := pair("phone")
	tablet, _ := pair("tablet")
	p := connect(t, s.businessListener, phone, pin)

	for _, mode := range []string{"read-only", "on-request", "workspace-write"} {
		q := agent.CreateRequest{Source: "orca", Provider: provider, CWD: root, Prompt: "start", PermissionMode: mode, IdempotencyKey: mode}
		p.raw("POST", "agents/session/create", q, nil, 400)
	}
	if orcaCalls.Load() != 0 || launches.Load() != 0 {
		t.Fatal("unavailable permission override reached a provider")
	}

	// Direct reconnects must not depend on a preceding overview refresh.
	if provider == agent.Antigravity {
		p.raw("POST", "agents/session/send", agent.SendRequest{SessionID: "archive", Message: "blocked", IdempotencyKey: "cold"}, nil, 409)
	}
	archive, _ := p.do("GET", "/v1/agents/session?sessionId=archive", nil, nil, 200)
	if !bytes.Contains(archive, []byte(`"messages":[]`)) || !bytes.Contains(archive, []byte(`"pendingApprovals":[]`)) {
		t.Fatal("missing arrays")
	}
	overview := func() agentOverview {
		var v agentOverview
		p.raw("GET", "agents/overview", nil, &v, 200)
		if v.Sessions == nil || v.PendingApprovals == nil || v.Capabilities.Kind != "capabilities" || v.RemoteDesktop.SunshinePort == 0 {
			t.Fatalf("invalid overview %+v", v)
		}
		return v
	}
	first := overview()
	if len(first.Sessions) != 1 || first.Sessions[0].Writable || first.Sessions[0].Source != "cli_discovered" || len(first.PendingApprovals) != 0 {
		t.Fatal(first)
	}
	for _, path := range []string{"agents/overview?sessionId=x", "agents/session", "agents/session?sessionId=x&foo=z", "agents/session?sessionId=x&sessionId=y", "shares?sessionId=x"} {
		p.raw("GET", path, nil, nil, 400)
	}
	p.raw("GET", "agents/session?sessionId=unknown", nil, nil, 404)
	p.raw("POST", "agents/overview", nil, nil, 405)
	p.raw("POST", "agents/session/create", map[string]string{"provider": provider, "title": "x", "cwd": "", "prompt": "", "idempotencyKey": "extra", "extra": "unknown"}, nil, 400)
	p.raw("POST", "agents/session/create", agent.CreateRequest{Provider: provider, CWD: private, IdempotencyKey: "private"}, nil, 400)
	for id, status := range map[string]int{"archive": 409, "unknown": 404} {
		p.raw("POST", "agents/session/send", agent.SendRequest{SessionID: id, Message: "blocked", IdempotencyKey: "bad"}, nil, status)
		p.raw("POST", "agents/session/interrupt", map[string]string{"sessionId": id}, nil, status)
	}

	q := agent.CreateRequest{Provider: provider, Title: "Task", Prompt: "approve", IdempotencyKey: "create"}
	var created, replay agent.AgentSession
	p.raw("POST", "agents/session/create", q, &created, 200)
	p.raw("POST", "agents/session/create", q, &replay, 200)
	if created != replay || launches.Load() != 1 || created.Provider != provider || !created.Writable || created.Source != "pane_managed" || created.CWD != root || !crypto.ValidID(created.SessionID) {
		t.Fatal(created, replay)
	}
	q.Title = "different"
	p.raw("POST", "agents/session/create", q, nil, 409)
	detail := func(status string) agent.Detail {
		until := time.Now().Add(10 * time.Second)
		for {
			var d agent.Detail
			p.raw("GET", "agents/session?sessionId="+created.SessionID, nil, &d, 200)
			if d.Session.Status == status {
				return d
			}
			if time.Now().After(until) || !d.Session.Writable {
				t.Fatalf("expected %s, got %s", status, d.Session.Status)
			}
			time.Sleep(10 * time.Millisecond)
		}
	}
	d := detail("awaiting_approval")
	if len(d.Messages) < 2 || d.Messages[1].Role != "assistant" || d.Messages[1].Text != "hello world" || len(d.PendingApprovals) != 1 {
		t.Fatal("stream or approval missing")
	}
	approval := d.PendingApprovals[0]
	v := overview()
	if len(v.PendingApprovals) != 1 || v.PendingApprovals[0] != approval || approval.Provider != provider || approval.SessionID != created.SessionID || approval.Summary == "" || approval.Detail == "" {
		t.Fatal("approval mismatch")
	}
	status, err := s.adminStatus()
	must(t, err)
	if status["activeAgentSessions"] != 1 || status["pendingApprovals"] != 1 || status["sunshineRunning"] == nil {
		t.Fatal("desktop summary missing")
	}

	event := func(p *phoneClient, device string, since int64, typ string) events.Notification {
		// Wait for the ledger commit, then verify the actual control envelope.
		f, err := s.feed(device)
		must(t, err)
		until := time.Now().Add(10 * time.Second)
		for {
			b, err := f.CatchUp(t.Context(), since, s.agents.CheckApproval)
			must(t, err)
			if len(b.Items) > 0 {
				break
			}
			if time.Now().After(until) {
				t.Fatal("missing " + typ)
			}
			time.Sleep(10 * time.Millisecond)
		}
		var n events.Notification
		p.call("events/catch-up", events.CatchUpRequest{Kind: "catch_up", SinceSeq: since}, &n)
		if n.EventType != typ || n.Agent != provider || n.Delivery != events.DirectOnly || n.ThirdPartyPush || n.SignalingRelay {
			t.Fatal(n)
		}
		return n
	}
	n := event(p, "phone", 0, events.AwaitingApproval)
	if n.ApprovalRef == nil || n.ApprovalRef.ApprovalID != approval.ApprovalID || n.Seq != 1 {
		t.Fatal(n)
	}
	decide := agent.DecisionRequest{ApprovalID: approval.ApprovalID, Decision: "approve", IdempotencyKey: "decide"}
	var result, again agent.Decision
	p.raw("POST", "agents/approval/decide", decide, &result, 200)
	p.raw("POST", "agents/approval/decide", decide, &again, 200)
	if result != again || result.ApprovalID != approval.ApprovalID || result.Status != "approved" {
		t.Fatal(result)
	}
	decide.Decision = "reject"
	p.raw("POST", "agents/approval/decide", decide, nil, 409)
	decide.IdempotencyKey = "other"
	p.raw("POST", "agents/approval/decide", decide, nil, 409)
	complete := event(p, "phone", n.Seq, events.Completed)
	if complete.Seq != 2 || !strings.HasPrefix(complete.DedupeKey, "turn_completed_") {
		t.Fatal(complete)
	}
	// The disconnected tablet should skip the stale approval and get the
	// same completion from its own SQLite ledger after it reconnects.
	other := connect(t, s.businessListener, tablet, pin)
	offline := event(other, "tablet", 0, events.Completed)
	if offline.Seq != 2 || offline.DedupeKey != complete.DedupeKey {
		t.Fatal(offline)
	}

	send := func(text string) {
		msg := agent.SendRequest{SessionID: created.SessionID, Message: text, IdempotencyKey: crypto.Nonce()}
		p.raw("POST", "agents/session/send", msg, &created, 200)
		p.raw("POST", "agents/session/send", msg, &replay, 200)
		if created != replay || created.Status != "running" {
			t.Fatal("send replay mismatch")
		}
		msg.Message = "conflict"
		p.raw("POST", "agents/session/send", msg, nil, 409)
	}
	send("reject")
	d = detail("awaiting_approval")
	if provider == agent.Codex && (!strings.Contains(d.PendingApprovals[0].Detail, "delete C:/other/test.txt") || strings.Contains(d.PendingApprovals[0].Detail, root)) {
		t.Fatal("file approval omitted the actual operation or substituted the workspace")
	}
	decide.ApprovalID = d.PendingApprovals[0].ApprovalID
	decide.IdempotencyKey = "deny"
	p.raw("POST", "agents/approval/decide", decide, &result, 200)
	if result.Status != "rejected" {
		t.Fatal(result)
	}
	detail("idle")
	send("wait")
	p.raw("POST", "agents/session/interrupt", map[string]string{"sessionId": created.SessionID}, &created, 200)
	d = detail("idle")
	users := 0
	for _, m := range d.Messages {
		if m.Role == "user" {
			users++
		}
	}
	if users != 3 || len(d.PendingApprovals) != 0 {
		t.Fatal("send duplicated or approval retained")
	}
	send("fail")
	d = detail("idle")
	encoded, err := json.Marshal(d)
	must(t, err)
	if bytes.Contains(encoded, []byte("PRIVATE_TOKEN")) {
		t.Fatal("provider error leaked")
	}
	failed := event(p, "phone", 5, events.AwaitingReply)
	if failed.Seq != 6 || !strings.HasPrefix(failed.DedupeKey, "turn_failed_") {
		t.Fatal(failed)
	}
	send("wait")
	detail("running")
	var handles []windows.Handle
	if provider == agent.Codex {
		data, err := os.ReadFile(filepath.Join(root, "pids"))
		must(t, err)
		var pids [2]uint32
		_, err = fmt.Sscan(string(data), &pids[0], &pids[1])
		must(t, err)
		for _, pid := range pids {
			h, err := windows.OpenProcess(windows.SYNCHRONIZE, false, pid)
			must(t, err)
			defer windows.CloseHandle(h)
			handles = append(handles, h)
		}
	}
	must(t, s.Close())
	for _, h := range handles {
		if code, err := windows.WaitForSingleObject(h, 0); err != nil || code != windows.WAIT_OBJECT_0 {
			t.Fatal("agent process survived server close")
		}
	}
}
