package agent

import (
	"encoding/json"
	"strconv"
	"strings"
	"time"

	"pane/daemon/internal/events"
)

// codex-cli 0.179.0 v2. Always start a fresh thread, route reviews to a
// person and preserve the workspace sandbox even on a permissive CLI profile.
func (r *rpc) startThread(cwd string) string {
	var v struct{ Thread struct{ ID string } }
	if !r.call(2, "thread/start", object{"cwd": cwd, "approvalPolicy": "on-request", "approvalsReviewer": "user", "sandbox": "workspace-write", "ephemeral": true}, &v) {
		return ""
	}
	return v.Thread.ID
}

func (s *managed) startTurn(text string) object {
	return request(s.requestID, "turn/start", object{"threadId": s.remote, "input": []object{{"type": "text", "text": text, "text_elements": []any{}}}})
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
			s.message("tool", v.Item.Command+"\n", v.Item.ID, false)
		case "fileChange":
			s.trackPatch(patchKey{v.TurnID, v.Item.ID}, v.Item.Changes)
		case "mcpToolCall":
			s.message("tool", v.Item.Type, v.Item.ID, false)
		}
	case "item/fileChange/patchUpdated":
		s.trackPatch(patchKey{v.TurnID, v.ItemID}, v.Changes)
	case "item/agentMessage/delta":
		s.message("assistant", v.Delta, v.ItemID, true)
	case "item/commandExecution/outputDelta", "item/fileChange/outputDelta":
		s.message("tool", v.Delta, v.ItemID, true)
	case "item/completed":
		switch v.Item.Type {
		case "agentMessage":
			s.message("assistant", v.Item.Text, v.Item.ID, false)
		case "commandExecution":
			s.message("tool", v.Item.AggregatedOutput, v.Item.ID, false)
		case "fileChange":
			key := patchKey{v.TurnID, v.Item.ID}
			s.trackPatch(key, v.Item.Changes)
			delete(s.patches, key)
			s.invalidatePatch(key)
		case "mcpToolCall":
			s.message("tool", v.Item.Type, v.Item.ID, false)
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
