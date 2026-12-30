package signalrelay

import (
	"context"
	"os"
	"os/exec"
	"path/filepath"
	"testing"
	"time"
)

func TestServerlessDeployments(t *testing.T) {
	dir := filepath.Join("..", "..", "..", "deploy")
	const harness = "cloudflare-worker/test_worker.mjs"
	for _, name := range []string{
		"relay.mjs", "cloudflare-worker/src/worker.js", "cloudflare-worker/wrangler.toml",
		"cloudflare-worker/package.json", harness, "deno-deploy/main.ts", "deno.json",
	} {
		if info, err := os.Stat(filepath.Join(dir, name)); err != nil || !info.Mode().IsRegular() || info.Size() == 0 {
			t.Fatalf("missing deployment asset %q: %v", name, err)
		}
	}
	node, err := exec.LookPath("node")
	if err != nil {
		t.Skip("Node is not installed, skipping serverless wire tests")
	}
	ctx, cancel := context.WithTimeout(t.Context(), time.Minute)
	defer cancel()
	cmd := exec.CommandContext(ctx, node, filepath.Join(dir, harness))
	if output, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("serverless wire tests: %v\n%s", err, output)
	}
}
