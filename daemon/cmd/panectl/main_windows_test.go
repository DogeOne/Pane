package main

import (
	"bytes"
	"context"
	"encoding/json/v2"
	"io"
	"strings"
	"testing"

	"pane/daemon/internal/admin"
	"pane/daemon/internal/server"
)

func TestLocalCommands(t *testing.T) {
	dir := t.TempDir()
	s, err := server.Start(server.Config{DataDir: dir, PairAddr: "127.0.0.1:0", MTLSAddr: "127.0.0.1:0", DisableMDNS: true,
		AgentRunner: func(context.Context, string, ...string) ([]byte, error) { return nil, io.EOF }})
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	runCmd := func(args ...string) string {
		t.Helper()
		var stdout bytes.Buffer
		if err := run(t.Context(), append([]string{"--data-dir", dir}, args...), strings.NewReader(""), &stdout); err != nil {
			t.Fatal(err)
		}
		return stdout.String()
	}
	if !strings.Contains(runCmd("status"), "hostKeyFingerprint") || strings.TrimSpace(runCmd("devices")) != "[]" {
		t.Fatal("status")
	}
	root := t.TempDir()
	runCmd("share", "add", "music", root, "--browse", "--search", "--stat", "--preview", "--download", "--upload", "--organize", "--recycle")
	var shares []admin.Share
	if err = json.Unmarshal([]byte(runCmd("share", "list")), &shares); err != nil || len(shares) != 1 || !shares[0].Permissions.Recycle || !shares[0].Permissions.Download || shares[0].Path != root {
		t.Fatal(err, shares)
	}
	runCmd("share", "remove", "music")
	if strings.TrimSpace(runCmd("share", "list")) != "[]" {
		t.Fatal("share retained")
	}
}
