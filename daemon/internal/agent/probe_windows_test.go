package agent

import (
	"context"
	"errors"
	"strings"
	"testing"

	"pane/daemon/internal/crypto"
	"pane/daemon/internal/scheduler"
)

// scheduler.Encode validates the control payload against the embedded
// agent-events root (matrix and both capabilities objects) with formats on.
func checkMatrix(t *testing.T, m Matrix) string {
	t.Helper()
	raw, err := crypto.Canonical(m)
	if err != nil {
		t.Fatal(err)
	}
	if _, err = scheduler.Encode(scheduler.Message{Version: 1, MessageID: "m", RequestID: "r", Lane: scheduler.Control, Payload: raw}); err != nil {
		t.Fatal(err)
	}
	return string(raw)
}

func TestReadOnlyMatrix(t *testing.T) {
	commands := map[string]string{
		"codex.exe --version":         "codex-cli 0.179.0\r\n",
		"codex.exe --help":            "Commands:\n  app-server   test\n  remote-control   test\n  app    PRIVATE",
		"codex.exe app-server --help": "   --listen  PRIVATE\n  --stdio\n  --ws-auth",
		"agy.exe --version":           "1.6.4",
		"agy.exe --help":              "  acp   test\n  agentapi  test\n  --conversation   PRIVATE\n  remote-control    test",
		"agy.exe help acp":            "  --stdio",
		"agy.exe help agentapi":       "  new-conversation test\n  send-message  test",
	}
	m := Probe(t.Context(), func(_ context.Context, name string, args ...string) ([]byte, error) {
		key := name + " " + strings.Join(args, " ")
		out, ok := commands[key]
		if !ok {
			t.Fatalf("unexpected command %q", key)
		}
		delete(commands, key)
		return []byte(out), nil
	})
	raw := checkMatrix(t, m)
	if len(commands) != 0 || m.Codex.Version != "0.179.0" || m.Antigravity.Version != "1.6.4" ||
		strings.Contains(raw, "PRIVATE") || strings.Count(raw, `"unverified"`) != 16 {
		t.Fatal(commands, raw)
	}
	for _, want := range []string{"app-server", "--listen", "--ws-auth", "expectedTurnId", "ACP cannot load", "new-conversation", "send-message"} {
		if !strings.Contains(raw, want) {
			t.Fatal(want, raw)
		}
	}
	// The full five-tier vocabulary also survives the embedded schema.
	m.Codex.LiveProgress = NativeApp
	m.Codex.Approval = OfficialEntry
	m.Antigravity.CreateTask = RemoteDesktop
	m.Antigravity.Interrupt = Failed
	checkMatrix(t, m)
}

func TestProbeMissingOrMalformed(t *testing.T) {
	m := Probe(t.Context(), func(_ context.Context, name string, args ...string) ([]byte, error) {
		if len(args) != 1 {
			t.Fatal("unadvertised subcommand", args)
		}
		if name == "agy.exe" {
			return nil, errors.New("PRIVATE")
		}
		return []byte("codex-cli 0.179.0\nPRIVATE"), nil
	})
	raw := checkMatrix(t, m)
	if strings.Contains(raw, "PRIVATE") || m.Codex.Version != "unknown" || m.Antigravity.Version != "unknown" ||
		strings.Count(raw, `"unverified"`) != 16 {
		t.Fatal(raw)
	}
}
