package agent

import (
	"encoding/json"
	"strconv"
	"strings"

	"pane/daemon/internal/events"
)

// Antigravity 1.6.4 returns the complete selection after each change.
// Set the model first because it determines the available thought levels.
func (r *rpc) newSession(q AgentSession) (string, int) {
	var v struct{ SessionID string }
	id := 2
	if !r.call(id, "session/new", object{"cwd": q.CWD, "mcpServers": []any{}}, &v) || v.SessionID == "" || len(v.SessionID) > 512 {
		return "", id
	}
	for _, option := range []struct{ key, value string }{{"model", q.Model}, {"thought_level", q.Effort}} {
		if option.value == "" {
			continue
		}
		id++
		var result struct {
			ConfigOptions []struct{ ID, CurrentValue string }
		}
		params := object{"sessionId": v.SessionID, "configId": option.key, "value": option.value}
		if !r.call(id, "session/set_config_option", params, &result) {
			return "", id
		}
		var model, effort string
		for _, selected := range result.ConfigOptions {
			switch selected.ID {
			case "model":
				model = selected.CurrentValue
			case "thought_level":
				effort = selected.CurrentValue
			}
		}
		if q.Model != "" && model != q.Model || option.key == "thought_level" && effort != q.Effort {
			return "", id
		}
	}
	return v.SessionID, id
}

func (s *managed) prompt(text string) object {
	return request(s.requestID, "session/prompt", object{"sessionId": s.remote, "prompt": []object{{"type": "text", "text": text}}})
}

func (s *managed) cancelPrompt() {
	// ACP cancellation is a notification. The prompt still has a response.
	s.queue(object{"method": "session/cancel", "params": object{"sessionId": s.remote}})
}

type acpTool struct {
	Title, ToolCallID, Status string
	Kind                      string
	Locations                 []struct{ Path string }
	RawInput                  json.RawMessage
}

type acpParams struct {
	SessionID string
	Update    struct {
		acpTool
		SessionUpdate string
		Content       json.RawMessage
	}
	ToolCall acpTool
	Options  []struct{ Kind, OptionID string }
}

func (s *managed) acp(p packet) *events.Event {
	if p.Method == "" {
		if s.turn == "" || string(p.ID) != strconv.Itoa(s.requestID) {
			return nil
		}
		var res struct{ StopReason string }
		if len(p.Error) != 0 || json.Unmarshal(p.Result, &res) != nil {
			return s.finish(true)
		}
		return s.finish(res.StopReason != "end_turn" && res.StopReason != "cancelled")
	}
	var v acpParams
	if json.Unmarshal(p.Params, &v) != nil || v.SessionID != s.remote || s.turn == "" {
		if len(p.ID) > 0 {
			s.queue(unsupported(p.ID))
		}
		return nil
	}
	if len(p.ID) > 0 {
		if p.Method != "session/request_permission" {
			s.queue(unsupported(p.ID))
			return nil
		}
		return s.acpApproval(p.ID, v)
	}
	if p.Method != "session/update" {
		return nil
	}
	u := v.Update
	switch u.SessionUpdate {
	case "agent_message_chunk", "agent_thought_chunk":
		var content struct{ Type, Text string }
		if json.Unmarshal(u.Content, &content) == nil && content.Type == "text" {
			role := "assistant"
			if u.SessionUpdate == "agent_thought_chunk" {
				role = "thinking"
			}
			s.message(role, content.Text, "", true)
		}
	case "tool_call", "tool_call_update":
		block := Message{Role: "tool", Title: u.Title, Status: toolStatus(u.Status)}
		var parts []struct {
			Type, Path, OldText, NewText string
			Content                      struct{ Type, Text string }
		}
		if json.Unmarshal(u.Content, &parts) == nil {
			var output, diff strings.Builder
			for _, part := range parts {
				switch part.Type {
				case "content":
					if part.Content.Type == "text" {
						output.WriteString(part.Content.Text)
					}
				case "diff":
					block.Kind = "diff"
					block.Title = first(part.Path, u.Title)
					writeDiff(&diff, part.Path, part.OldText, part.NewText)
				}
			}
			block.Text, block.Diff = output.String(), diff.String()
		}
		s.block(block, u.ToolCallID, false)
	}
	return nil
}

func acpCancelled() object {
	return object{"outcome": object{"outcome": "cancelled"}}
}

func (s *managed) acpApproval(id json.RawMessage, v acpParams) *events.Event {
	var allow object
	deny := acpCancelled()
	for _, opt := range v.Options {
		if opt.OptionID == "" || len(opt.OptionID) > 512 {
			continue
		}
		reply := object{"outcome": object{"outcome": "selected", "optionId": opt.OptionID}}
		switch opt.Kind {
		case "allow_once":
			allow = reply
		case "reject_once":
			deny = reply
		}
	}
	tool := v.ToolCall
	// ACP rawInput is arbitrary JSON. Only surface known display fields.
	var input struct{ Command, Path string }
	_ = json.Unmarshal(tool.RawInput, &input)
	parts := []string{tool.Title, tool.Kind, input.Command, input.Path}
	for _, location := range tool.Locations {
		parts = append(parts, location.Path)
	}
	detail := strings.TrimSpace(strings.Join(parts, "\n"))
	if detail == "" {
		allow = nil
	}
	if s.Status == "interrupting" {
		deny = acpCancelled()
	}
	return s.ask(id, "Allow tool once", detail, allow, deny)
}
