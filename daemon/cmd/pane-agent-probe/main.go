// Command pane-agent-probe prints only the v1 matrix. No prompts or
// session identifiers are accepted.
package main

import (
	"context"
	"encoding/json/v2"
	"os"

	"pane/daemon/internal/agent"
)

func main() {
	if len(os.Args) != 1 {
		os.Exit(2)
	}
	if err := json.MarshalWrite(os.Stdout, agent.Probe(context.Background(), nil)); err != nil {
		os.Exit(1)
	}
	if _, err := os.Stdout.WriteString("\n"); err != nil {
		os.Exit(1)
	}
}
