package desktop

import (
	"context"
	"strings"
	"testing"
	"time"

	"pane/daemon/internal/agent"
	"pane/daemon/internal/agent/testdata/peer"
	"pane/daemon/internal/events"
)

func TestAgentPeer(t *testing.T) { peer.Run(t) }

func desktopOrca(ctx context.Context, bin string, args ...string) ([]byte, error) {
	switch strings.Join(args[:2], " ") {
	case "agent list":
		return []byte(`{"ok":true,"result":{"agents":[{"kind":"chat","agent":"codex","orcaSessionId":"chat","title":"Test chat"}]}}`), nil
	case "agent read":
		return []byte(`{"ok":true,"result":{"entries":[{"kind":"message","role":"assistant","text":"<test>"}]}}`), nil
	default:
		return []byte(`{"ok":true,"result":{}}`), nil
	}
}

func TestAgentPanel(t *testing.T) {
	for _, s := range []string{"已连接本机 Orca", "未检测到 Orca", "Orca not detected", "Connected to local Orca", "agents.approve", "agents.reject", "批准", "Approve", "agentApprovals", "messageList", "transcript", "Pane Direct"} {
		if !strings.Contains(page("test", true), s) {
			t.Error("missing panel element", s)
		}
	}
	feed := make(chan events.Event, 8)
	m := agent.NewManager(agent.Options{DataDir: t.TempDir(), OrcaRunner: desktopOrca, Command: peer.Command, Discover: func() []agent.AgentSession { return nil }, OnEvent: func(e events.Event) { feed <- e }})
	defer m.Close()
	c := &Controller{agents: m, ctx: t.Context()}
	next := func(kind string) {
		select {
		case e := <-feed:
			if e.EventType != kind {
				t.Fatal(e)
			}
		case <-time.After(5 * time.Second):
			t.Fatal("missing", kind)
		}
	}
	for _, choice := range []string{"approve", "reject"} {
		s, err := m.Create(t.Context(), "phone", agent.CreateRequest{CWD: t.TempDir(), Provider: agent.Codex, Prompt: choice, IdempotencyKey: choice})
		check(t, err)
		next(agent.ApprovalRequired)
		res, err := c.handle(request{Method: "agents.overview"})
		check(t, err)
		d := res.(agent.Dashboard)
		if !d.OrcaAvailable || len(d.PendingApprovals) != 1 {
			t.Fatal(d)
		}
		a := d.PendingApprovals[0]
		value, err := c.handle(request{Method: "agents.session", Target: s.SessionID})
		check(t, err)
		if value.(agent.Detail).PendingApprovals[0] != a || choice == "approve" && !strings.Contains(a.Detail, "dir") || choice == "reject" && !strings.Contains(a.Detail, "-old") {
			t.Fatal(a)
		}
		req := request{Method: "agents." + choice, Target: a.ApprovalID}
		_, err = c.handle(req)
		check(t, err)
		next(agent.TurnCompleted)
		if _, err = c.handle(req); err == nil {
			t.Fatal("approval reused")
		}
	}
}
