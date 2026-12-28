package main

import (
	"bytes"
	"context"
	"encoding/json/v2"
	"io"
	"strings"
	"testing"
	"time"

	"pane/daemon/internal/admin"
	"pane/daemon/internal/files"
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
	t.Run("RejectPreapproval", func(t *testing.T) {
		ctx, cancel := context.WithTimeout(t.Context(), time.Second)
		defer cancel()
		var output bytes.Buffer
		if err := run(ctx, []string{"--data-dir", dir, "pair", "--yes"}, strings.NewReader(""), &output); err == nil || !strings.Contains(output.String(), "flag provided but not defined") {
			t.Fatal("preapproval must be rejected before issuing any invite")
		}
	})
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
	for _, args := range [][]string{{}, {"--browse=false"}, {"--unknown"}, {root, "--stat"}} {
		if run(t.Context(), append([]string{"--data-dir", dir, "share", "update", "music"}, args...), nil, io.Discard) == nil {
			t.Fatal("accepted invalid permission update", args)
		}
	}
	if got := strings.TrimSpace(runCmd("share", "update", "music", "--recycle")); got != "{}" {
		t.Fatal("unexpected update response", got)
	}
	want := admin.Share{ID: "music", Path: root, Permissions: files.Permissions{Recycle: true}}
	if err = json.Unmarshal([]byte(runCmd("share", "list")), &shares); err != nil || len(shares) != 1 || shares[0] != want {
		t.Fatal(err, shares)
	}
	runCmd("share", "update", "music", "--browse", "--search", "--stat", "--preview", "--upload", "--download", "--organize")
	want.Permissions = files.Permissions{Browse: true, Search: true, Stat: true, Preview: true, Upload: true, Download: true, Organize: true}
	if err = json.Unmarshal([]byte(runCmd("share", "list")), &shares); err != nil || len(shares) != 1 || shares[0] != want {
		t.Fatal(err, shares)
	}
	runCmd("share", "remove", "music")
	if strings.TrimSpace(runCmd("share", "list")) != "[]" {
		t.Fatal("share retained")
	}
}
