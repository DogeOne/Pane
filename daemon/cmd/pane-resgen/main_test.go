package main

import (
	"bytes"
	"os"
	"os/exec"
	"path/filepath"
	"testing"
)

func TestGenerateCLI(t *testing.T) {
	dir := t.TempDir()
	ico, obj := filepath.Join(dir, "pane.ico"), filepath.Join(dir, "generated.syso")
	cmd := exec.Command("go", "run", "-mod=readonly", ".", "-generate-icon", "-ico", ico, "-out", obj,
		"-version", "1.1.0", "-desc", "Pane Setup", "-internal", "pane-setup", "-original", "Pane-Setup.exe")
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("%v: %s", err, out)
	}
	got, err := os.ReadFile(obj)
	if err != nil {
		t.Fatal(err)
	}
	want, err := os.ReadFile("../pane-setup/resource_windows_amd64.syso")
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(got, want) {
		t.Fatal("generated setup resources differ from checked-in object")
	}
}
