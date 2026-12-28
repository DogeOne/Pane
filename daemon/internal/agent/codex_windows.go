package agent

import (
	"encoding/json"
	"strconv"
	"strings"
	"time"

	"pane/daemon/internal/events"
)

// Both thread methods accept the same explicit sandbox overrides. The
// reasoning effort is a turn/start parameter in the v2 app-server schema.
func (r *rpc) startThread(q AgentSession, saved string) string {
	var v struct{ Thread struct{ ID string } }
	params := object{"cwd": q.CWD, "approvalPolicy": "on-request", "approvalsReviewer": "user", "sandbox": "workspace-write"}
	switch q.PermissionMode {
	case "read-only":
		params["sandbox"] = "read-only"
	case "workspace-write":
		params["approvalPolicy"] = "never"
	}
	if q.Model != "" {
		params["model"] = q.Model
	}
	method := "thread/start"
	if saved != "" {
		method = "thread/resume"
		params["threadId"] = saved
		params["excludeTurns"] = true
	}
	if !r.call(2, method, params, &v) || saved != "" && saved != v.Thread.ID {
		return ""
	}
	return v.Thread.ID
}

func (s *managed) startTurn(text string) object {
	params := object{"threadId": s.remote, "input": []object{{"type": "text", "text": text, "text_elements": []any{}}}}
	if s.Model != "" {
		params["model"] = s.Model
	}
	if s.Effort != "" {
		params["effort"] = s.Effort
	}
	return request(s.requestID, "turn/start", params)
}

func (s *managed) interruptTurn() {
	s.requestID++
	s.queue(request(s.requestID, "turn/interrupt", object{"threadId": s.remote, "turnId": s.remoteTurn}))
}

type codexTurn struct{ ID, Status string }
type codexParams struct {
	ThreadID, TurnID, ItemID, Delta string
	Turn                            codexTurn
	Item                            struct {
		ID, Type, Text, Command, AggregatedOutput string
		Status, Tool, Server                      string
		ExitCode                                  *int
		Summary, Content                          []string
		Changes                                   json.RawMessage
	}
	Changes                         json.RawMessage
	RequestID                       json.RawMessage
	Command, Reason, GrantRoot, CWD string
	Permissions                     json.RawMessage
	NetworkApprovalContext          struct{ Host string }
	WillRetry                       bool
}

func (s *managed) bindTurn(t codexTurn) *events.Event {
	if t.ID == "" || len(t.ID) > 512 {
		s.cancel()
		return nil
	}
	if s.remoteTurn != "" && s.remoteTurn != t.ID {
		return nil
	}
	if t.Status == "failed" || t.Status == "completed" || t.Status == "interrupted" {
		return s.finish(t.Status == "failed")
	}
	if s.remoteTurn == "" {
		s.remoteTurn = t.ID
		if s.Status == "interrupting" {
			s.interruptTurn()
		} else {
			s.deadline = time.Now().Add(turnLimit)
		}
	}
	return nil
}

func (s *managed) codex(p packet) *events.Event {
	if p.Method == "" {
		if s.turn == "" || string(p.ID) != strconv.Itoa(s.requestID) {
			return nil
		}
		if s.remoteTurn != "" && s.Status == "interrupting" {
			// Wait for turn/completed before admitting another send. If the
			// interrupt itself failed, close the process instead of losing control.
			if len(p.Error) != 0 {
				s.cancel()
			}
			return nil
		}
		var res struct{ Turn codexTurn }
		if len(p.Error) != 0 || json.Unmarshal(p.Result, &res) != nil {
			return s.finish(true)
		}
		return s.bindTurn(res.Turn)
	}
	var v codexParams
	if json.Unmarshal(p.Params, &v) != nil || v.ThreadID != s.remote || s.turn == "" {
		if len(p.ID) > 0 {
			s.queue(unsupported(p.ID))
		}
		return nil
	}
	if len(p.ID) > 0 {
		if v.TurnID == "" || v.TurnID != s.remoteTurn || v.ItemID == "" {
			s.queue(unsupported(p.ID))
			return nil
		}
		return s.codexApproval(p, v)
	}
	switch p.Method {
	case "turn/started":
		return s.bindTurn(v.Turn)
	case "turn/completed":
		if s.remoteTurn != "" && v.Turn.ID == s.remoteTurn {
			return s.finish(v.Turn.Status != "completed" && v.Turn.Status != "interrupted")
		}
		return nil
	case "serverRequest/resolved":
		for _, a := range s.manager.pending {
			if a.session == s && string(a.request) == string(v.RequestID) {
				s.manager.removeApproval(a)
			}
		}
		return nil
	}
	if s.remoteTurn == "" || v.TurnID != s.remoteTurn {
		return nil
	}
	switch p.Method {
	case "item/started":
		switch v.Item.Type {
		case "commandExecution":
			s.block(Message{Role: "tool", Title: v.Item.Command, Status: "running"}, v.Item.ID, false)
		case "fileChange":
			s.trackPatch(patchKey{v.TurnID, v.Item.ID}, v.Item.Changes)
		case "mcpToolCall":
			s.block(Message{Role: "tool", Title: first(v.Item.Tool, v.Item.Server, v.Item.Type), Status: "running"}, v.Item.ID, false)
		}
	case "item/fileChange/patchUpdated":
		s.trackPatch(patchKey{v.TurnID, v.ItemID}, v.Changes)
	case "item/agentMessage/delta":
		s.message("assistant", v.Delta, v.ItemID, true)
	case "item/reasoning/summaryTextDelta", "item/reasoning/textDelta", "item/reasoning/delta":
		s.message("thinking", v.Delta, v.ItemID, true)
	case "item/commandExecution/outputDelta", "item/fileChange/outputDelta":
		s.message("tool", v.Delta, v.ItemID, true)
	case "item/completed":
		status := toolStatus(first(v.Item.Status, "completed"))
		if v.Item.ExitCode != nil && *v.Item.ExitCode != 0 {
			status = "failed"
		}
		switch v.Item.Type {
		case "reasoning":
			s.message("thinking", first(strings.Join(v.Item.Summary, "\n"), strings.Join(v.Item.Content, "\n"), v.Item.Text), v.Item.ID, false)
		case "agentMessage":
			s.message("assistant", v.Item.Text, v.Item.ID, false)
		case "commandExecution":
			s.block(Message{Role: "tool", Title: v.Item.Command, Status: status, Text: v.Item.AggregatedOutput}, v.Item.ID, false)
		case "fileChange":
			key := patchKey{v.TurnID, v.Item.ID}
			if len(v.Item.Changes) != 0 {
				s.trackPatch(key, v.Item.Changes)
			}
			s.block(Message{Role: "tool", Kind: "diff", Status: status}, key.item, true)
			delete(s.patches, key)
			s.invalidatePatch(key)
		case "mcpToolCall":
			s.block(Message{Role: "tool", Title: v.Item.Tool, Status: status}, v.Item.ID, false)
		}
	case "error":
		if !v.WillRetry {
			return s.finish(true)
		}
	}
	return nil
}

func (s *managed) codexApproval(p packet, v codexParams) *events.Event {
	allow, deny := object{"decision": "accept"}, object{"decision": "decline"}
	var summary, action string
	switch p.Method {
	case "item/commandExecution/requestApproval":
		summary = "Run command"
		action = strings.TrimSpace(strings.Join([]string{v.Command, v.NetworkApprovalContext.Host, v.CWD}, "\n"))
	case "item/fileChange/requestApproval":
		return s.requestPatch(p.ID, v, allow, deny)
	case "item/permissions/requestApproval":
		summary = "Grant permissions for this turn"
		action = string(v.Permissions)
		deny = object{"permissions": object{}, "scope": "turn"}
		if !strings.HasPrefix(action, "{") {
			s.queue(object{"id": p.ID, "result": deny})
			return nil
		}
		allow = object{"permissions": v.Permissions, "scope": "turn"}
	default:
		s.queue(unsupported(p.ID))
		return nil
	}
	detail := strings.TrimSpace(action + "\n" + v.Reason)
	if detail == "" {
		allow = nil
	}
	return s.ask(p.ID, summary, detail, allow, deny)
}
