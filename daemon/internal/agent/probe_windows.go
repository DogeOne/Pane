// Package agent distinguishes evidence about a CLI from verified operations
// against the instance owning an original desktop session.
package agent

import (
	"context"
	"os/exec"
	"regexp"
	"strings"
	"time"

	"pane/daemon/internal/idempotency"
)

const (
	Codex       = "codex"
	Antigravity = "antigravity"
)

type Status string

const (
	NativeApp     Status = "native_app"
	OfficialEntry Status = "official_entry"
	RemoteDesktop Status = "remote_desktop"
	Failed        Status = "failed"
	Unverified    Status = "unverified"
)

type Capabilities struct {
	Version         string `json:"version"`
	Limitations     string `json:"limitations"`
	ListSessions    Status `json:"list_sessions"`
	LiveProgress    Status `json:"live_progress"`
	ContinueSession Status `json:"continue_session"`
	Notifications   Status `json:"notifications"`
	Approval        Status `json:"approval"`
	CreateTask      Status `json:"create_task"`
	Interrupt       Status `json:"interrupt"`
	SendAttachment  Status `json:"send_attachment"`
}

type Matrix struct {
	Kind        string       `json:"kind"`
	Codex       Capabilities `json:"codex"`
	Antigravity Capabilities `json:"antigravity"`
}

type Adapter interface {
	Probe(context.Context) Capabilities
	Write(context.Context, *idempotency.Ledger, string, idempotency.Binding, Write) (idempotency.Record, error)
}

type Runner func(context.Context, string, ...string) ([]byte, error)

type adapter struct {
	name string
	run  Runner
	live desktop
}

func NewCodex(run Runner) Adapter       { return &adapter{name: Codex, run: run} }
func NewAntigravity(run Runner) Adapter { return &adapter{name: Antigravity, run: run} }

func Probe(ctx context.Context, run Runner) Matrix {
	return Matrix{Kind: "capabilities", Codex: NewCodex(run).Probe(ctx), Antigravity: NewAntigravity(run).Probe(ctx)}
}

// No command is built from session data or CLI output. agy writes help
// to stderr. Only numeric versions and literal feature names may escape.
func (a *adapter) inspect(ctx context.Context, args ...string) string {
	exe := "codex.exe"
	if a.name == Antigravity {
		exe = "agy.exe"
	}
	ctx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	var out []byte
	var err error
	if a.run == nil {
		cmd := exec.CommandContext(ctx, exe, args...)
		cmd.WaitDelay = time.Second
		out, err = cmd.CombinedOutput()
	} else {
		out, err = a.run(ctx, exe, args...)
	}
	if err != nil {
		return ""
	}
	return strings.TrimSpace(string(out))
}

var numericVersion = regexp.MustCompile(`^[0-9]{1,6}\.[0-9]{1,6}\.[0-9]{1,6}$`)

// Match only advertised options/subcommands, not e.g. a word in an example.
func advertised(help, name string) bool {
	for line := range strings.SplitSeq(help, "\n") {
		fields := strings.Fields(line)
		if len(fields) > 0 && fields[0] == name {
			return true
		}
	}
	return false
}

func (a *adapter) Probe(ctx context.Context) Capabilities {
	version := a.inspect(ctx, "--version")
	if a.name == Codex {
		version = strings.TrimPrefix(version, "codex-cli ")
	}
	if !numericVersion.MatchString(version) {
		version = "unknown"
	}
	help := a.inspect(ctx, "--help")
	var features []string
	note := func(output string, names ...string) {
		for _, name := range names {
			if advertised(output, name) {
				features = append(features, name)
			}
		}
	}
	var limitation string
	if a.name == Codex {
		note(help, "app-server", "remote-control", "resume", "queue")
		if advertised(help, "app-server") {
			sub := a.inspect(ctx, "app-server", "--help")
			note(sub, "daemon", "proxy", "generate-json-schema", "--listen", "--stdio", "--ws-auth")
		}
		limitation = "Desktop App Server ownership and turn/steer with expectedTurnId unverified."
	} else {
		note(help, "acp", "conversations", "--conversation", "--project", "remote-control")
		if advertised(help, "acp") {
			note(a.inspect(ctx, "help", "acp"), "--stdio")
		}
		limitation = "ACP cannot load desktop-saved sessions. Sidecar agentapi not advertised in CLI help."
		if advertised(help, "agentapi") {
			note(help, "agentapi")
			note(a.inspect(ctx, "help", "agentapi"), "new-conversation", "send-message")
			limitation = "ACP cannot load desktop-saved sessions. Sidecar agentapi desktop binding unverified."
		}
	}
	if len(features) == 0 {
		features = []string{"no recognized features"}
	}
	// Even an advertised official entry has not been tested end to end.
	return Capabilities{
		Version: version, Limitations: "CLI help lists " + strings.Join(features, ", ") + ". " + limitation + " Desktop writes disabled.",
		ListSessions: Unverified, LiveProgress: Unverified, ContinueSession: Unverified, Notifications: Unverified,
		Approval: Unverified, CreateTask: Unverified, Interrupt: Unverified, SendAttachment: Unverified,
	}
}
