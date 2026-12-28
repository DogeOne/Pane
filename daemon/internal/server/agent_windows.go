package server

import (
	"context"
	"errors"
	"net/http"
	"net/url"
	"os"
	"time"

	"pane/daemon/internal/agent"
	"pane/daemon/internal/crypto"
	"pane/daemon/internal/events"
)

func (s *Server) agentWorkspace() (string, error) {
	shares, err := s.db.Shares()
	if err != nil {
		return "", err
	}
	if len(shares) > 0 {
		return shares[0].Path, nil
	}
	return os.UserHomeDir()
}

// Keep the bridge reason in the dedupe key. The v1 notification schema
// supports only these three states. A failed turn needs the user's attention.
func (s *Server) agentEvent(e events.Event) {
	switch e.EventType {
	case agent.ApprovalRequired:
		e.EventType = events.AwaitingApproval
	case agent.TurnCompleted:
		e.EventType = events.Completed
	case agent.TurnFailed:
		e.EventType = events.AwaitingReply
	default:
		return
	}
	ids, err := s.db.ActiveIDs()
	if err != nil {
		return
	}
	for _, device := range ids {
		// Publish revalidates each pairing, including devices currently offline.
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		_ = s.Publish(ctx, device, e)
		cancel()
	}
}

type agentOverview struct {
	Capabilities     agent.Matrix         `json:"capabilities"`
	RemoteDesktop    agent.RemoteInfo     `json:"remoteDesktop"`
	Sessions         []agent.AgentSession `json:"sessions"`
	PendingApprovals []agent.Approval     `json:"pendingApprovals"`
}

func (c *client) agentRequest(w http.ResponseWriter, r *http.Request, op string, raw []byte) {
	ctx := r.Context()
	m := c.server.agents
	var result any
	var err error
	get := op == "agents/overview" || op == "agents/session"
	if get && r.Method != http.MethodGet || !get && r.Method != http.MethodPost {
		w.WriteHeader(http.StatusMethodNotAllowed)
		return
	}
	switch op {
	case "agents/overview":
		sessions, pending := m.Overview()
		result = agentOverview{c.server.matrix, agent.ProbeRemote(ctx), sessions, pending}
	case "agents/session":
		q, e := url.ParseQuery(r.URL.RawQuery)
		if e != nil || len(q) != 1 || len(q["sessionId"]) != 1 {
			w.WriteHeader(400)
			return
		}
		result, err = m.Session(q.Get("sessionId"))
	case "agents/session/create":
		var q agent.CreateRequest
		if q, err = crypto.DecodeWire[agent.CreateRequest](raw); err == nil {
			result, err = m.Create(ctx, c.device, q)
		}
	case "agents/session/send":
		var q agent.SendRequest
		if q, err = crypto.DecodeWire[agent.SendRequest](raw); err == nil {
			result, err = m.Send(ctx, c.device, q)
		}
	case "agents/session/interrupt":
		type interrupt struct {
			SessionID string `json:"sessionId"`
		}
		var q interrupt
		if q, err = crypto.DecodeWire[interrupt](raw); err == nil {
			result, err = m.Interrupt(ctx, q.SessionID)
		}
	case "agents/approval/decide":
		var q agent.DecisionRequest
		if q, err = crypto.DecodeWire[agent.DecisionRequest](raw); err == nil {
			result, err = m.Decide(ctx, c.device, q)
		}
	default:
		w.WriteHeader(http.StatusNotFound)
		return
	}
	if ctx.Err() != nil {
		panic(http.ErrAbortHandler)
	}
	switch {
	case err == nil:
		send(w, 200, result)
	case errors.Is(err, agent.ErrSessionUnknown):
		w.WriteHeader(404)
	case errors.Is(err, agent.ErrConflict), errors.Is(err, agent.ErrReadOnlySession), errors.Is(err, agent.ErrApprovalClosed):
		w.WriteHeader(409)
	case errors.Is(err, agent.ErrCapacity):
		w.WriteHeader(429)
	case errors.Is(err, agent.ErrUnavailable):
		w.WriteHeader(503)
	default:
		failure(w, "", err)
	}
}
