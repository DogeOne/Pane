package main

import (
	"bytes"
	"encoding/json/v2"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"pane/daemon/internal/server"
	"pane/daemon/internal/store"
)

func TestOfflineShareRepairCommands(t *testing.T) {
	dir, parent := t.TempDir(), t.TempDir()
	s, err := server.Start(server.Config{DataDir: dir, MTLSAddr: "127.0.0.1:0", PairAddr: "127.0.0.1:0", DisableMDNS: true})
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	runCLI := func(want error, args ...string) string {
		t.Helper()
		var out bytes.Buffer
		err := run(t.Context(), args, nil, &out)
		if !errors.Is(err, want) {
			t.Fatal(args, err, out.String())
		}
		return out.String()
	}
	runCLI(nil, "--data-dir", dir, "share", "add", "parent", parent, "--browse", "--download")
	for _, name := range []string{"Child", "other"} {
		path := filepath.Join(parent, name)
		if err = os.Mkdir(path, 0700); err != nil {
			t.Fatal(err)
		}
		runCLI(nil, "--data-dir", dir, "share", "add", name, path, "--stat")
	}
	if err = s.Close(); err != nil {
		t.Fatal(err)
	}
	for _, name := range []string{"Child", "other"} {
		path := filepath.Join(parent, name)
		if err = os.Rename(path, path+"-moved"); err != nil {
			t.Fatal(err)
		}
	}
	out := runCLI(errUnavailable, "share", "repair", "--data-dir", dir)
	var report struct {
		Unavailable []store.UnavailableShare `json:"unavailable"`
		Forgotten   *store.UnavailableShare  `json:"forgotten"`
	}
	if err = json.Unmarshal([]byte(out), &report); err != nil || len(report.Unavailable) != 2 || report.Unavailable[0].ParentShareID != "parent" || report.Unavailable[0].Reason != "missing" || strings.Contains(out, "grant") || strings.Contains(out, "fileId") {
		t.Fatal(err, out)
	}
	for _, id := range []string{"child", "parent", "missing"} {
		runCLI(store.ErrShareChanged, "share", "repair", "--data-dir", dir, "--forget", id)
	}
	if err = run(t.Context(), []string{"share", "repair", "--data-dir", dir, "--forget", "Child", "--forget", "other"}, nil, &bytes.Buffer{}); err == nil {
		t.Fatal("accepted multiple deletions")
	}
	out = runCLI(errUnavailable, "--data-dir", dir, "share", "repair", "--forget", "Child", "--human")
	if !strings.Contains(out, "WARNING") || !strings.Contains(out, parent) || !strings.Contains(out, "Forgot share Child") {
		t.Fatal(out)
	}
	out = runCLI(nil, "share", "forget-unavailable", "other", "--data-dir", dir)
	if err = json.Unmarshal([]byte(out), &report); err != nil || len(report.Unavailable) != 0 || report.Forgotten == nil || report.Forgotten.ShareID != "other" || report.Forgotten.ParentShareWarning == "" {
		t.Fatal(err, out)
	}
	if got := runCLI(nil, "share", "repair", "--data-dir", dir); strings.TrimSpace(got) != `{"unavailable":[]}` {
		t.Fatal(got)
	}
}
