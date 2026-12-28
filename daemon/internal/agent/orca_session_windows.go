package agent

import (
	"context"
	"fmt"
	"slices"
	"strings"
	"time"

	"pane/daemon/internal/crypto"
	"pane/daemon/internal/idempotency"
)

func (b *orcaBridge) session(ctx context.Context, id string) (AgentSession, error) {
	view := b.view(ctx)
	if !view.available {
		return AgentSession{}, ErrUnavailable
	}
	for _, s := range view.sessions {
		if s.SessionID == id {
			return s, nil
		}
	}
	return AgentSession{}, ErrSessionUnknown
}

func selector(id string) string { return "orca_session_id:" + strings.TrimPrefix(id, "orca_") }

type orcaEntry struct {
	Kind, Role, Text, Title, Name, State, Status, Diff, ID string
	CreatedAt                                              orcaTime
}

func (b *orcaBridge) read(ctx context.Context, id string) (Detail, error) {
	s, err := b.session(ctx, id)
	if err != nil {
		return Detail{}, err
	}
	var res struct {
		OrcaSessionID, State string
		Entries              []orcaEntry
	}
	err = b.call(ctx, &res, "agent", "read", selector(id), "--environment", "local", "--limit", "100")
	if err != nil {
		return Detail{}, err
	}
	if res.OrcaSessionID != "" && "orca_"+res.OrcaSessionID != id {
		return Detail{}, ErrSessionUnknown
	}
	if res.State != "" {
		s.Status = agentState(res.State)
	}
	d := Detail{Session: s, Messages: []Message{}, PendingApprovals: []Approval{}}
	size := 0
	for i, e := range res.Entries {
		msg := Message{Role: e.Role, Kind: "text", Title: tail(first(e.Title, e.Name), 8192), CreatedAt: e.CreatedAt.Time}
		if msg.CreatedAt.IsZero() {
			msg.CreatedAt = s.CreatedAt
		}
		switch e.Kind {
		case "tool", "tool_call", "diff":
			msg.Role = "tool"
		case "reasoning", "thinking":
			msg.Role = "thinking"
		case "system":
			msg.Role = "system"
		case "message":
		default:
			continue
		}
		switch msg.Role {
		case "user", "assistant":
		case "tool":
			msg.Kind = "tool"
			msg.Status = toolStatus(first(e.State, e.Status, "completed"))
			if e.Kind == "diff" || e.Diff != "" {
				msg.Kind = "diff"
				msg.Diff = tail(e.Diff, maxText-len(msg.Title))
			}
		case "thinking":
			msg.Kind = "thinking"
			msg.Title = first(msg.Title, "Thinking")
		case "system":
			msg.Kind = "system"
		default:
			continue
		}
		msg.ID = crypto.SHA256([]byte(fmt.Sprintf("%s/%d/%s/%s/%s", id, i, msg.Role, msg.Kind, e.ID)))
		msg.Text = tail(e.Text, maxText-len(msg.Title)-len(msg.Diff))
		d.Messages = append(d.Messages, msg)
		size += msg.size()
		for size > maxText || len(d.Messages) > maxMessages {
			size -= d.Messages[0].size()
			d.Messages = d.Messages[1:]
		}
		d.Session.LastPreview = preview(first(msg.Text, msg.Title, msg.Diff))
	}
	return d, nil
}

func (b *orcaBridge) remember(s AgentSession) {
	b.mu.Lock()
	defer b.mu.Unlock()
	list := slices.Clone(b.cached.sessions)
	if i := slices.IndexFunc(list, func(x AgentSession) bool { return x.SessionID == s.SessionID }); i >= 0 {
		list[i] = s
	} else {
		list = append(list, s)
	}
	b.cached.sessions = list
}

// The local CLI treats a flag-shaped positional value as an option.
// Its explicit --text=value and --prompt=value forms keep it one value.
func orcaText(args []string, flag, text string) []string {
	if strings.HasPrefix(text, "-") {
		return append(args, flag+"="+text)
	}
	if flag == "--prompt" {
		args = append(args, flag)
	}
	return append(args, text)
}

func (b *orcaBridge) send(ctx context.Context, device string, q SendRequest, body idempotency.Body) (AgentSession, error) {
	var s AgentSession
	prepare := func() error {
		if strings.ContainsRune(q.Message, 0) {
			return crypto.ErrWire
		}
		var err error
		s, err = b.session(ctx, q.SessionID)
		if err != nil {
			return err
		}
		if !s.Writable || s.Source != "orca_chat" {
			return ErrReadOnlySession
		}
		return nil
	}
	return once(ctx, b.manager, device, q.IdempotencyKey, "send_message", body, prepare, func() (AgentSession, error) {
		args := orcaText([]string{"agent", "send", selector(q.SessionID)}, "--text", q.Message)
		if q.Now {
			args = append(args, "--now")
		}
		var receipt struct{}
		retry := []string{"--retry-request", q.IdempotencyKey}
		if strings.HasPrefix(q.IdempotencyKey, "-") {
			retry = []string{"--retry-request=" + q.IdempotencyKey}
		}
		err := b.local(ctx, &receipt, append(slices.Clone(args), retry...)...)
		// Orca 1.4.323 accepts only a prior Orca-issued UUID for replay.
		// This effect runs only after a fresh durable claim. Never fall back
		// on ambiguous failure, timeout, or a lost response.
		if err == errReplayOnly {
			err = b.local(ctx, &receipt, args...)
		}
		if err != nil {
			return AgentSession{}, err
		}
		view := b.view(ctx)
		for _, updated := range mapAgents(b.list(ctx), slices.Clone(view.workspaces)) {
			if updated.SessionID == s.SessionID {
				updated.keepSelection(s)
				s = updated
				break
			}
		}
		s.LastPreview = preview(q.Message)
		b.remember(s)
		return s, nil
	})
}

func (b *orcaBridge) launch(ctx context.Context, q CreateRequest, w WorkspaceInfo) (AgentSession, error) {
	args := []string{"agent", "launch", "--environment", "local", "--agent", q.Provider, "--worktree", first(w.selector, "path:"+q.CWD), "--surface", "chat"}
	if q.Model != "" {
		args = append(args, "--model", q.Model)
	}
	if q.Effort != "" {
		args = append(args, "--effort", q.Effort)
	}
	if q.Prompt != "" {
		args = orcaText(args, "--prompt", q.Prompt)
	}
	var result struct {
		OrcaSessionID string
		Launch        struct {
			OrcaSessionID string
			Outcome       struct{ Kind, Handle, OrcaSessionID string }
			Receipt       struct{ OrcaSessionID string }
		}
	}
	if b.call(ctx, &result, args...) != nil {
		return AgentSession{}, ErrUnavailable
	}
	outcome := result.Launch.Outcome
	id := first(result.OrcaSessionID, result.Launch.OrcaSessionID, outcome.OrcaSessionID, result.Launch.Receipt.OrcaSessionID)
	if strings.HasPrefix(outcome.Handle, "orca_session_id:") {
		id = outcome.Handle
	}
	id = strings.TrimPrefix(id, "orca_session_id:")
	if outcome.Kind == "terminal" || id == "" || !crypto.ValidID("orca_"+id) {
		return AgentSession{}, ErrUnavailable
	}
	now := time.Now().UTC()
	s := AgentSession{SessionID: "orca_" + id, Source: "orca_chat", Provider: q.Provider, Title: first(strings.TrimSpace(q.Title), q.Provider), CWD: q.CWD, WorkspaceID: w.WorkspaceID, WorkspaceName: w.Name, RepoName: w.Repo, Branch: w.Branch, Model: q.Model, Effort: q.Effort, LastPreview: preview(q.Prompt), CreatedAt: now, UpdatedAt: now, Writable: true, CanSendNow: true, Status: "idle"}
	if q.Prompt != "" {
		s.Status = "working"
	}
	b.remember(s)
	return s, nil
}
