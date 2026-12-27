package agent

import (
	"context"
	"errors"
	"os"
	"strings"
	"testing"
	"time"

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

func TestProbeOutputLimit(t *testing.T) {
	const helper = "PANE_TEST_NOISY_PROBE"
	if mode := os.Getenv(helper); mode != "" {
		// An actual subprocess attempts to write 8 MiB to stderr. The
		// mixed case exceeds the shared limit by one byte across streams.
		var block [maxProbeOutput / 2]byte
		if mode == "mixed" {
			os.Stdout.Write(block[:])
			os.Stderr.Write(block[:])
			os.Stderr.Write([]byte{'x'})
		} else {
			for range (8 << 20) / len(block) {
				if _, err := os.Stderr.Write(block[:]); err != nil {
					break
				}
			}
		}
		// Ignoring a broken pipe must not prevent prompt cancellation.
		time.Sleep(30 * time.Second)
		os.Exit(0)
	}
	exe, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	for _, mode := range []string{"stderr", "mixed"} {
		t.Setenv(helper, mode)
		ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
		raw, err := runProbe(ctx, exe, "-test.run=^TestProbeOutputLimit$")
		if ctx.Err() != nil || !errors.Is(err, errProbeOverflow) || raw != nil {
			cancel()
			t.Fatalf("%s captured %d bytes, error %v", mode, len(raw), err)
		}
		cancel()
	}
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	out := &probeOutput{cancel: cancel}
	if n, err := out.Write(make([]byte, maxProbeOutput)); n != maxProbeOutput || err != nil || ctx.Err() != nil {
		t.Fatal("rejected exact boundary", n, err)
	}
	if n, err := out.Write([]byte("more")); n != 0 || !errors.Is(err, errProbeOverflow) || ctx.Err() == nil || out.n != maxProbeOutput {
		t.Fatal("unbounded capture", n, err)
	}
	a := NewCodex(func(context.Context, string, ...string) ([]byte, error) {
		return []byte("codex-cli 1.2.3" + strings.Repeat(" ", maxProbeOutput)), nil
	})
	if c := a.Probe(t.Context()); c.Version != "unknown" {
		t.Fatal("used incomplete output", c)
	}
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
