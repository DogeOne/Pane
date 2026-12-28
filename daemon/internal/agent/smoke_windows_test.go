package agent

import (
	"context"
	"os"
	"testing"
	"time"
)

// Explicitly opt in to local CLI startup. No sessions, prompts or network
// operations are requested. Ordinary test runs only use the fake peers.
func TestLocalInitialize(t *testing.T) {
	if os.Getenv("PANE_AGENT_SMOKE") != "1" {
		t.Skip("set PANE_AGENT_SMOKE=1 for local initialize only")
	}
	for _, provider := range []string{Codex, Antigravity} {
		t.Run(provider, func(t *testing.T) {
			ctx, cancel := context.WithTimeout(t.Context(), 15*time.Second)
			defer cancel()
			cmd := localCommand(provider)
			r, err := startRPC(ctx, cmd, t.TempDir())
			if err != nil {
				t.Fatal(err)
			}
			defer r.close()
			if !r.initialize(provider) {
				t.Fatal("initialize failed")
			}
			t.Logf("initialize succeeded for PID %d", cmd.Process.Pid)
		})
	}
}
