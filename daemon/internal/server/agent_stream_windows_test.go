package server

import (
	"bufio"
	"context"
	"encoding/json/v2"
	"io"
	"net/http"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"pane/daemon/internal/admin"
	"pane/daemon/internal/agent"
	"pane/daemon/internal/agent/testdata/peer"
	"pane/daemon/internal/crypto"
)

func TestAgentStreamHTTP2(t *testing.T) {
	dir := t.TempDir()
	var reads atomic.Int32
	fake := func(ctx context.Context, bin string, args ...string) ([]byte, error) {
		switch strings.Join(args[:2], " ") {
		case "agent list":
			return []byte(`{"ok":true,"result":{"agents":[{"orcaSessionId":"demo","kind":"chat","agent":"codex","state":"working"}]}}`), nil
		case "agent read":
			if reads.Add(1) < 3 {
				return []byte(`{"ok":true,"result":{"state":"working","entries":[]}}`), nil
			}
			return []byte(`{"ok":true,"result":{"state":"done","entries":[{"kind":"message","role":"assistant","text":"done"}]}}`), nil
		default:
			return []byte(`{"ok":true,"result":{}}`), nil
		}
	}
	s, err := Start(Config{DataDir: dir, MTLSAddr: "127.0.0.1:0", PairAddr: "127.0.0.1:0", DisableMDNS: true, OrcaRunner: fake, AgentCommand: peer.Command, AgentDiscover: func() []agent.AgentSession { return nil }, AgentRunner: func(context.Context, string, ...string) ([]byte, error) { return nil, io.EOF }})
	must(t, err)
	defer func() { must(t, s.Close()) }()
	a, err := admin.Dial(dir)
	must(t, err)
	defer a.Close()
	phone := func(device string) *phoneClient {
		key, err := crypto.NewIdentity()
		must(t, err)
		pin, secret := pairPhone(t, s, a, device, key, "")
		clear(secret)
		return connect(t, s.businessListener, key, pin)
	}
	p := phone("phone")
	var overview agentOverview
	p.raw("GET", "agents/overview", nil, &overview, 200)
	if !overview.OrcaAvailable || overview.Workspaces == nil || len(overview.Providers) != 2 || len(overview.Sessions) != 1 || !overview.Sessions[0].CanSendNow {
		t.Fatal(overview)
	}
	const path = "agents/stream?sessionId="
	p.raw("GET", path+"bad:id", nil, nil, 400)
	p.raw("GET", path+"missing", nil, nil, 404)
	p.raw("GET", path+"orca_unknown", nil, nil, 404)
	p.raw("GET", path+"x&sessionId=y", nil, nil, 400)
	p.raw("POST", path+"x", nil, nil, 405)

	open := func(p *phoneClient, id string) (*bufio.Reader, func()) {
		ctx, cancel := context.WithCancel(t.Context())
		t.Cleanup(cancel)
		req, err := http.NewRequestWithContext(ctx, "GET", "https://"+p.addr+"/v1/"+path+id, nil)
		must(t, err)
		res, err := p.http.Do(req)
		must(t, err)
		t.Cleanup(func() { res.Body.Close() })
		if res.ProtoMajor != 2 || res.StatusCode != 200 || res.Header.Get("Content-Type") != "text/event-stream; charset=utf-8" || res.Header.Get("Cache-Control") != "no-cache" || res.Header.Get("X-Accel-Buffering") != "no" {
			t.Fatal(res.Status, res.Header)
		}
		return bufio.NewReader(res.Body), cancel
	}
	line := func(r *bufio.Reader) string { v, err := r.ReadString('\n'); must(t, err); return v }
	event := func(r *bufio.Reader) agent.Detail {
		t.Helper()
		if v := line(r); v != "event: detail\n" {
			t.Fatalf("unexpected event %q", v)
		}
		data, ok := strings.CutPrefix(line(r), "data: ")
		if !ok || line(r) != "\n" {
			t.Fatal("invalid framing")
		}
		var detail agent.Detail
		must(t, json.Unmarshal([]byte(data), &detail))
		return detail
	}
	closed := func(r *bufio.Reader) {
		t.Helper()
		start := time.Now()
		if _, err := r.ReadByte(); err == nil {
			t.Fatal("stream received data after termination")
		}
		for len(s.agentStreams) > 0 && time.Since(start) < 2*time.Second {
			time.Sleep(10 * time.Millisecond)
		}
		if len(s.agentStreams) > 0 || time.Since(start) > 3*time.Second {
			t.Fatal("handler still running")
		}
	}

	orca, cancel := open(p, "orca_demo")
	if event(orca).Session.Status != "working" {
		t.Fatal("missing initial detail")
	}
	if d := event(orca); d.Session.Status != "done" || reads.Load() != 3 {
		t.Fatal("duplicate or missing Orca event", d, reads.Load())
	}
	cancel()
	closed(orca)

	var created agent.AgentSession
	p.raw("POST", "agents/session/create", map[string]string{"source": "direct", "workspaceId": "", "permissionMode": "on-request", "model": "", "effort": "", "title": "Test", "cwd": t.TempDir(), "prompt": "", "idempotencyKey": "create", "provider": "codex"}, &created, 200)
	stream, cancel := open(p, created.SessionID)
	if event(stream).Session.Status != "idle" {
		t.Fatal("initial detail")
	}
	start := time.Now()
	p.raw("POST", "agents/session/send", map[string]any{"sessionId": created.SessionID, "message": "approve", "idempotencyKey": "send", "now": false}, nil, 200)
	detail := event(stream)
	if time.Since(start) < 100*time.Millisecond || len(detail.PendingApprovals) != 1 || len(detail.Messages) != 2 || detail.Messages[1].Text != "hello world" || !detail.Session.CanInterrupt {
		t.Fatal("deltas not coalesced", detail)
	}
	p.raw("POST", "agents/approval/decide", agent.DecisionRequest{ApprovalID: detail.PendingApprovals[0].ApprovalID, Decision: "approve", IdempotencyKey: "approve"}, nil, 200)
	if d := event(stream); d.Session.Status != "idle" || len(d.PendingApprovals) != 0 || d.Session.CanInterrupt {
		t.Fatal(d)
	}
	start = time.Now()
	if line(stream) != ": keepalive\n" || line(stream) != "\n" || time.Since(start) < 14*time.Second {
		t.Fatal("missing keepalive")
	}
	cancel()
	closed(stream)
	revoked, _ := open(p, created.SessionID)
	event(revoked)
	must(t, a.Call(t.Context(), "revoke", admin.ID{ID: "phone"}, nil))
	closed(revoked)
	last, _ := open(phone("tablet"), created.SessionID)
	event(last)
	must(t, s.Close())
	closed(last)
}

func TestAgentOptionalWireFields(t *testing.T) {
	for _, s := range []string{
		`{"sessionId":"a","message":"x","idempotencyKey":"b","now":null}`,
		`{"sessionId":"a","message":"x","idempotencyKey":"b","now":false,"now":true}`,
		`{"sessionId":"a","message":"x","idempotencyKey":"b","extra":""}`,
		`{"sessionId":"a","message":"x","now":true}`,
	} {
		if _, err := decodeAgent[agent.SendRequest]([]byte(s)); err == nil {
			t.Fatal("accepted", s)
		}
	}
	for _, extra := range []string{"", `,"now":false`, `,"now":true`} {
		raw := `{"sessionId":"a","message":"x","idempotencyKey":"b"` + extra + `}`
		if q, err := decodeAgent[agent.SendRequest]([]byte(raw)); err != nil || q.Now != strings.HasSuffix(extra, "true") {
			t.Fatal(raw, q, err)
		}
	}
}
