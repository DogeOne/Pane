package files_test

import (
	"bytes"
	"crypto/rand"
	"crypto/sha256"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"golang.org/x/sys/windows"
	"pane/daemon/internal/files"
	"pane/daemon/internal/recycle"
)

const device = "phone"

var perms = files.Permissions{Recycle: true, Organize: true, Stat: true}

func must(t *testing.T, err error) {
	t.Helper()
	if err != nil {
		t.Fatal(err)
	}
}

func fixture(t *testing.T) (*files.Registry, string) {
	t.Helper()
	dir := t.TempDir()
	reg := files.NewRegistry()
	t.Cleanup(func() { _ = reg.Close() })
	must(t, reg.Add("bin", dir, perms))
	return reg, dir
}

func binDir(t *testing.T, dir string) string {
	t.Helper()
	user, err := windows.GetCurrentProcessToken().GetTokenUser()
	must(t, err)
	return filepath.Join(filepath.VolumeName(dir)+`\`, "$Recycle.Bin", user.User.Sid.String())
}

func binNames(t *testing.T, dir, suffix string) []string {
	t.Helper()
	matches, err := filepath.Glob(filepath.Join(binDir(t, dir), "$?*"+suffix))
	must(t, err)
	return matches
}

func TestShellRoundTrip(t *testing.T) {
	t.Run("File", func(t *testing.T) { roundTrip(t, false) })
	t.Run("Directory", func(t *testing.T) { roundTrip(t, true) })
}

func roundTrip(t *testing.T, directory bool) {
	reg, dir := fixture(t)
	if !strings.EqualFold(filepath.VolumeName(dir), "D:") {
		t.Skip("requires the isolated D: test area")
	}
	suffix := ".p" + rand.Text()[:12]
	name := "recycle-" + rand.Text()[:8] + suffix
	path := filepath.Join(dir, name)
	target := files.Path("bin", name)
	data := []byte("Pane P0-06 verified recycle round trip\n")
	before := sha256.Sum256(data)
	file := path
	if directory {
		file = filepath.Join(path, "nested", "item")
		must(t, os.MkdirAll(filepath.Dir(file), 0700))
	}
	must(t, os.WriteFile(file, data, 0600))
	if len(binNames(t, dir, suffix)) != 0 {
		t.Fatal("test suffix collision")
	}
	var result recycle.Result
	err := reg.WithIsolatedRecycleTarget(device, target, func(rt *files.RecycleTarget) error {
		var callErr error
		result, callErr = recycle.Perform(rt, nil)
		// Only attempt cleanup while the original identity handle is still live.
		if result.Receipt == nil && result.PreFlags&0x80 != 0 {
			for _, candidate := range binNames(t, dir, suffix) {
				if strings.HasPrefix(filepath.Base(candidate), "$R") {
					result.Receipt, _ = rt.Confirm(candidate)
				}
			}
		}
		return callErr
	})
	receipt := result.Receipt
	t.Logf("PreDeleteItem flags=%#x, PostDeleteItem flags=%#x hrDelete=%#x confirmed=%t",
		result.PreFlags, result.PostFlags, result.DeleteHR, receipt != nil)
	matches := binNames(t, dir, suffix)
	if receipt != nil {
		if _, statErr := os.Lstat(path); !errors.Is(statErr, os.ErrNotExist) {
			t.Error("original path still present")
		}
		if len(matches) != 2 {
			t.Errorf("expected one $I/$R pair, got %d", len(matches))
		}
		if err := recycle.Restore(reg, "other", target, receipt); err != files.AccessDenied {
			t.Errorf("wrong device got %v", err)
		}
		if err := recycle.Restore(reg, device, files.Path("bin", "elsewhere"), receipt); err != files.AccessDenied {
			t.Errorf("wrong destination got %v", err)
		}
		must(t, recycle.Restore(reg, device, target, receipt))
	}
	if got := len(binNames(t, dir, suffix)); got != 0 {
		t.Fatalf("test bin residue %d, suffix %s", got, suffix)
	}
	must(t, err)
	if result.PreFlags&0x80 == 0 || result.PostFlags&0x80 == 0 || receipt == nil {
		t.Fatal("missing confirmation")
	}
	contents, err := os.ReadDir(dir)
	must(t, err)
	if len(contents) != 1 {
		t.Fatalf("found %d files after restore", len(contents))
	}
	restored, err := os.ReadFile(file)
	must(t, err)
	if sha256.Sum256(restored) != before {
		t.Fatal("restored bytes differ")
	}
	t.Logf("verified original absent, restored SHA-256 %x, test bin residue=0", before)
}

func unchanged(t *testing.T, path string, old os.FileInfo, want []byte) {
	t.Helper()
	info, err := os.Stat(path)
	must(t, err)
	got, err := os.ReadFile(path)
	must(t, err)
	if !os.SameFile(old, info) || info.ModTime() != old.ModTime() || !bytes.Equal(got, want) {
		t.Fatal("refusal changed original")
	}
}

func TestPreDeleteRecheckCancelsRealShell(t *testing.T) {
	reg, dir := fixture(t)
	if !strings.EqualFold(filepath.VolumeName(dir), "D:") {
		t.Skip("requires the isolated D: test area")
	}
	suffix := ".p" + rand.Text()[:12]
	name := "refuse" + suffix
	data := []byte("the original")
	path := filepath.Join(dir, name)
	must(t, os.WriteFile(path, data, 0600))
	orig, err := os.Stat(path)
	must(t, err)
	calls := 0
	var result recycle.Result
	err = reg.WithIsolatedRecycleTarget(device, files.Path("bin", name), func(tgt *files.RecycleTarget) error {
		var callErr error
		result, callErr = recycle.Perform(tgt, func() bool { calls++; return calls == 1 })
		return callErr
	})
	if err != files.RecycleUnavailable || result.Receipt != nil || calls != 2 || result.PreFlags&0x80 == 0 {
		t.Fatalf("expected real callback cancellation, calls=%d pre=%#x err=%v", calls, result.PreFlags, err)
	}
	unchanged(t, path, orig, data)
	if len(binNames(t, dir, suffix)) != 0 {
		t.Fatal("aborted operation created bin item")
	}
	t.Logf("PreDeleteItem flags=%#x, policy change cancelled, original unchanged", result.PreFlags)
}
