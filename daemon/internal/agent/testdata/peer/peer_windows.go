// Package peer is a scripted subprocess shared by the manager and HTTP tests.
// It exits on unexpected frames, including wrong approval IDs and decisions.
package peer

import (
	"encoding/json"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"syscall"
	"testing"
	"time"

	"golang.org/x/sys/windows"
)

type obj = map[string]any

func Command(provider string) *exec.Cmd {
	exe, _ := os.Executable()
	return exec.Command(exe, "-test.run=^TestAgentPeer$", "--", provider)
}

type frame struct {
	JSONRPC string
	Method  string
	ID      json.RawMessage
	Params  struct {
		ClientInfo                                                                   struct{ Name string }
		ProtocolVersion                                                              int
		ClientCapabilities                                                           obj
		Model, Effort                                                                string
		ConfigID, Value                                                              string
		Ephemeral, ExcludeTurns                                                      bool
		CWD, ApprovalPolicy, ApprovalsReviewer, Sandbox, SessionID, ThreadID, TurnID string
		MCPServers                                                                   []obj
		Prompt, Input                                                                []struct{ Type, Text string }
	}
	Result struct {
		Decision, Scope string
		Permissions     obj
		Outcome         struct{ Outcome, OptionID string }
	}
}

func check(ok bool) {
	if !ok {
		os.Exit(2)
	}
}

func Run(t *testing.T) {
	if len(os.Args) < 3 || os.Args[len(os.Args)-2] != "--" {
		t.Skip("subprocess only")
	}
	provider := os.Args[len(os.Args)-1]
	if provider == "sleep" {
		time.Sleep(90 * time.Second)
		os.Exit(1)
	}
	if provider == "tree" {
		child := Command("sleep")
		child.SysProcAttr = &syscall.SysProcAttr{HideWindow: true, CreationFlags: windows.CREATE_NO_WINDOW}
		check(child.Start() == nil)
		check(os.WriteFile("pids", []byte(fmt.Sprint(os.Getpid(), " ", child.Process.Pid)), 0600) == nil)
		provider = "codex"
	}
	resume := provider == "resume" || provider == "resume-error"
	custom := resume || provider == "custom" || provider == "readonly"
	codex := provider == "codex" || custom || provider == "empty" || provider == "first-turn"
	dec, enc := json.NewDecoder(os.Stdin), json.NewEncoder(os.Stdout)
	read := func(method string) frame {
		var f frame
		check(dec.Decode(&f) == nil && f.JSONRPC == "2.0")
		if provider == "first-turn" && f.Method == "thread/resume" {
			check(f.Params.ThreadID == "unmaterialized")
			check(enc.Encode(obj{"id": f.ID, "error": obj{"code": -32600, "message": "no rollout found for thread id"}}) == nil)
			os.Exit(0)
		}
		check(f.Method == method)
		return f
	}
	write := func(v obj) {
		// Real Codex frames do not echo the optional version member.
		if !codex {
			v["jsonrpc"] = "2.0"
		}
		check(enc.Encode(v) == nil)
	}
	reply := func(id json.RawMessage, result obj) { write(obj{"id": id, "result": result}) }
	notify := func(method string, params obj) { write(obj{"method": method, "params": params}) }
	cwd, _ := os.Getwd()
	init := read("initialize")
	check(init.Params.ClientInfo.Name != "" && len(init.ID) != 0)
	if provider == "crash-at-init" {
		os.Exit(2)
	}
	if provider == "hang" {
		time.Sleep(90 * time.Second)
		os.Exit(1)
	}
	if codex {
		reply(init.ID, obj{"userAgent": "codex-cli/0.179.0"})
		check(len(read("initialized").ID) == 0)
		method := "thread/start"
		if resume {
			method = "thread/resume"
		}
		f := read(method)
		check(filepath.Clean(f.Params.CWD) == cwd && !f.Params.Ephemeral && f.Params.ApprovalsReviewer == "user")
		policy, sandbox := "on-request", "workspace-write"
		if custom {
			check(f.Params.Model == "test-model")
			if provider == "readonly" {
				sandbox = "read-only"
			} else {
				policy = "never"
			}
		}
		check(f.Params.ApprovalPolicy == policy && f.Params.Sandbox == sandbox)
		if resume {
			check(f.Params.ThreadID == "thread" && f.Params.ExcludeTurns)
		}
		if provider == "resume-error" {
			write(obj{"id": f.ID, "error": obj{"message": "unavailable"}})
			os.Exit(0)
		}
		thread := "thread"
		if provider == "empty" {
			thread = "unmaterialized"
		}
		reply(f.ID, obj{"thread": obj{"id": thread}})
	} else {
		check(init.Params.ProtocolVersion == 1 && init.Params.ClientCapabilities != nil)
		reply(init.ID, obj{"protocolVersion": 1, "agentCapabilities": obj{}})
		f := read("session/new")
		check(filepath.Clean(f.Params.CWD) == cwd && f.Params.MCPServers != nil)
		reply(f.ID, obj{"sessionId": "session"})
		if provider == "acp-config" || provider == "acp-reject" || provider == "acp-mismatch" {
			option := func(id, key, value string) frame {
				f := read("session/set_config_option")
				check(string(f.ID) == id && f.Params.SessionID == "session" && f.Params.ConfigID == key && f.Params.Value == value)
				return f
			}
			settings := func(model, effort string) obj {
				return obj{"configOptions": []obj{{"id": "model", "currentValue": model}, {"id": "thought_level", "currentValue": effort}}}
			}
			model := option("3", "model", "gemini-4-carbon")
			reply(model.ID, settings("gemini-4-carbon", "medium"))
			effort := option("4", "thought_level", "low")
			switch provider {
			case "acp-reject":
				write(obj{"id": effort.ID, "error": obj{"code": -32602, "message": "unsupported effort"}})
			case "acp-mismatch":
				reply(effort.ID, settings("gemini-4-neon", "low"))
			default:
				reply(effort.ID, settings("gemini-4-carbon", "low"))
			}
		}
	}

	for n := 1; ; n++ {
		method := "session/prompt"
		if codex {
			method = "turn/start"
		}
		f := read(method)
		check(len(f.ID) > 0)
		input := f.Params.Prompt
		turn := "turn-" + strconv.Itoa(n)
		if codex {
			check(f.Params.ThreadID == "thread")
			if custom {
				check(f.Params.Model == "test-model" && f.Params.Effort == "high")
			}
			input = f.Params.Input
			progress := obj{"id": turn, "status": "inProgress", "items": []any{}}
			reply(f.ID, obj{"turn": progress})
			notify("turn/started", obj{"threadId": "thread", "turn": progress})
		} else {
			check(f.Params.SessionID == "session")
			if provider == "acp-config" && n == 1 {
				check(string(f.ID) == "5")
			}
		}
		check(len(input) == 1 && input[0].Type == "text")
		text := input[0].Text
		if text == "crash" {
			os.Exit(3)
		}
		for _, chunk := range []string{"hello ", "world"} {
			if codex {
				notify("item/agentMessage/delta", obj{"threadId": "thread", "turnId": turn, "itemId": "answer", "delta": chunk})
			} else {
				notify("session/update", obj{"sessionId": "session", "update": obj{"sessionUpdate": "agent_message_chunk", "content": obj{"type": "text", "text": chunk}}})
			}
		}
		if codex {
			notify("item/completed", obj{"threadId": "thread", "turnId": turn, "item": obj{"id": "answer", "type": "agentMessage", "text": "hello world"}})
		} else {
			notify("session/update", obj{"sessionId": "session", "update": obj{"sessionUpdate": "tool_call", "title": "Inspect file", "toolCallId": "tool"}})
		}
		status, reason := "completed", "end_turn"
		switch text {
		case "wait":
			if codex {
				stop := read("turn/interrupt")
				check(stop.Params.ThreadID == "thread" && stop.Params.TurnID == turn && len(stop.ID) != 0)
				reply(stop.ID, obj{})
			} else {
				stop := read("session/cancel")
				check(stop.Params.SessionID == "session" && len(stop.ID) == 0)
			}
			status, reason = "interrupted", "cancelled"
		case "cancel-pending":
			if codex {
				write(obj{"method": "item/commandExecution/requestApproval", "id": 7, "params": obj{"threadId": "thread", "turnId": turn, "itemId": "tool", "command": "dir"}})
				stop := read("turn/interrupt")
				check(stop.Params.TurnID == turn)
				deny := read("")
				check(string(deny.ID) == "7" && deny.Result.Decision == "decline")
				reply(stop.ID, obj{})
			} else {
				write(obj{"method": "session/request_permission", "id": 7, "params": obj{"sessionId": "session", "toolCall": obj{"toolCallId": "tool", "title": "Run command", "rawInput": obj{"command": "dir"}}, "options": []obj{{"kind": "allow_once", "optionId": "yes"}, {"kind": "reject_once", "optionId": "no"}}}})
				stop := read("session/cancel")
				check(stop.Params.SessionID == "session")
				deny := read("")
				check(string(deny.ID) == "7" && deny.Result.Outcome.Outcome == "cancelled")
			}
			status, reason = "interrupted", "cancelled"
		case "approve", "reject", "permissions", "race":
			if codex {
				method := "item/commandExecution/requestApproval"
				params := obj{"itemId": "tool", "threadId": "thread", "turnId": turn, "startedAtMs": 50, "command": "dir", "cwd": cwd, "reason": "Inspect file"}
				if text == "permissions" {
					method = "item/permissions/requestApproval"
					params["permissions"] = obj{"network": obj{"enabled": true}}
				} else if text == "reject" {
					method = "item/fileChange/requestApproval"
					notify("item/started", obj{"threadId": "thread", "turnId": turn, "item": obj{
						"id": "tool", "type": "fileChange", "status": "inProgress",
						"changes": []obj{{"kind": obj{"type": "delete"}, "path": "C:/other/test.txt", "diff": "-old"}},
					}})
					params = obj{"itemId": "tool", "threadId": "thread", "turnId": turn, "startedAtMs": 50}
				}
				write(obj{"method": method, "params": params, "id": "approval-" + turn})
				res := read("")
				check(string(res.ID) == strconv.Quote("approval-"+turn))
				switch text {
				case "permissions":
					check(res.Result.Scope == "turn" && res.Result.Permissions["network"].(obj)["enabled"] == true)
				case "approve":
					check(res.Result.Decision == "accept")
				case "reject":
					check(res.Result.Decision == "decline")
				case "race":
					check(res.Result.Decision == "accept" || res.Result.Decision == "decline")
				}
			} else {
				options := []obj{{"kind": "allow_always", "optionId": "unsafe"}, {"kind": "reject_once", "optionId": "no"}, {"kind": "allow_once", "optionId": "yes"}}
				write(obj{"method": "session/request_permission", "params": obj{"sessionId": "session", "toolCall": obj{"title": "Inspect file", "toolCallId": "tool"}, "options": options}, "id": 50 + n})
				res := read("")
				check(string(res.ID) == strconv.Itoa(50+n) && res.Result.Outcome.Outcome == "selected")
				choice := res.Result.Outcome.OptionID
				if text == "race" {
					check(choice == "yes" || choice == "no")
				} else if text == "reject" {
					check(choice == "no")
				} else {
					check(choice == "yes")
				}
			}
		case "fail":
			if !codex {
				write(obj{"id": f.ID, "error": obj{"code": -32000, "message": "PRIVATE_TOKEN"}})
				continue
			}
			status = "failed"
		}
		if codex {
			final := obj{"threadId": "thread", "turn": obj{"id": turn, "status": status, "items": []any{}}}
			notify("turn/completed", final)
			notify("turn/completed", final)
		} else {
			reply(f.ID, obj{"stopReason": reason})
		}
	}
}
