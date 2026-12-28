package server

import (
	"context"
	"encoding/json/jsontext"
	"encoding/json/v2"
	"errors"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"time"

	"pane/daemon/internal/agent"
	"pane/daemon/internal/crypto"
	"pane/daemon/internal/events"
)

func (s *Server) agentShares() []agent.WorkspaceInfo {
	shares, err := s.db.Shares()
	if err != nil {
		return nil
	}
	var list []agent.WorkspaceInfo
	for _, share := range shares {
		list = append(list, agent.WorkspaceInfo{WorkspaceID: "share_" + share.ID, Name: filepath.Base(share.Path), Path: share.Path, Source: "share"})
	}
	return list
}

// The embedded desktop uses the same manager and approval claims as the
// authenticated HTTP endpoints, without exposing a second listener.
func (s *Server) Agents() *agent.Manager { return s.agents }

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
	agent.Dashboard
	Capabilities  agent.Matrix     `json:"capabilities"`
	RemoteDesktop agent.RemoteInfo `json:"remoteDesktop"`
}

// Optional additions can be omitted or explicitly sent at their default.
// Retain DecodeWire's rejection of missing original fields, nulls, unknown
// members and duplicate keys.
func decodeAgent[T agent.CreateRequest | agent.SendRequest](raw []byte) (T, error) {
	var zero T
	var fields map[string]jsontext.Value
	if json.Unmarshal(raw, &fields) != nil {
		return zero, crypto.ErrWire
	}
	switch any(zero).(type) {
	case agent.CreateRequest:
		for _, k := range []string{"source", "workspaceId", "model", "effort", "permissionMode"} {
			if string(fields[k]) == `""` {
				delete(fields, k)
			}
		}
	case agent.SendRequest:
		if string(fields["now"]) == "false" {
			delete(fields, "now")
		}
	}
	raw, err := json.Marshal(fields)
	if err != nil {
		return zero, crypto.ErrWire
	}
	return crypto.DecodeWire[T](raw)
}

func (c *client) agentRequest(w http.ResponseWriter, r *http.Request, op string, raw []byte) {
	ctx := r.Context()
	m := c.server.agents
	var result any
	var err error
	get := op == "agents/overview" || op == "agents/session" || op == "agents/stream"
	if get && r.Method != http.MethodGet || !get && r.Method != http.MethodPost {
		w.WriteHeader(http.StatusMethodNotAllowed)
		return
	}
	switch op {
	case "agents/overview":
		result = agentOverview{m.Dashboard(ctx), c.server.matrix, agent.ProbeRemote(ctx)}
	case "agents/session", "agents/stream":
		q, e := url.ParseQuery(r.URL.RawQuery)
		if e != nil || len(q) != 1 || len(q["sessionId"]) != 1 || !crypto.ValidID(q.Get("sessionId")) {
			w.WriteHeader(400)
			return
		}
		if op == "agents/stream" {
			err = streamAgent(w, ctx, m, q.Get("sessionId"))
			if err == nil {
				return
			}
		} else {
			result, err = m.SessionContext(ctx, q.Get("sessionId"))
		}
	case "agents/session/create":
		var q agent.CreateRequest
		if q, err = decodeAgent[agent.CreateRequest](raw); err == nil {
			result, err = m.Create(ctx, c.device, q)
		}
	case "agents/session/send":
		var q agent.SendRequest
		if q, err = decodeAgent[agent.SendRequest](raw); err == nil {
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
