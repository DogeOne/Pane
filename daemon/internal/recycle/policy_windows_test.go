package recycle

import (
	"bytes"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"unicode/utf16"

	"golang.org/x/sys/windows"
	"pane/daemon/internal/files"
)

type policyFunc func(string, string) (policy, error)

func (f policyFunc) inspect(d, v string) (policy, error) { return f(d, v) }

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

type testTarget struct {
	name  string
	bytes int64
}

func (t testTarget) Path() string    { return t.name }
func (t testTarget) Volume() string  { return "Volume{isolated}" }
func (t testTarget) PathLength() int { return len(utf16.Encode([]rune(t.name))) }
func (t testTarget) Size() int64     { return t.bytes }

func TestRefuseBeforeShell(t *testing.T) {
	for _, tc := range []struct {
		name   string
		change func(*policy)
	}{
		{"NukeOnDelete", func(p *policy) { p.nukeOnDelete = true }},
		{"OverQuota", func(p *policy) { p.maxCapacityMB = 1 }},
		{"DirectoryOverQuota", func(p *policy) { p.maxCapacityMB = 1 }},
		{"ZeroQuota", func(p *policy) { p.maxCapacityMB = 0 }},
		{"BinFull", func(p *policy) { p.used = p.maxCapacityMB << 20 }},
		{"Removable", func(p *policy) { p.driveType = windows.DRIVE_REMOVABLE }},
		{"Network", func(p *policy) { p.driveType = windows.DRIVE_REMOTE }},
		{"RAM", func(p *policy) { p.driveType = windows.DRIVE_RAMDISK }},
		{"Unknown", func(p *policy) { p.driveType = windows.DRIVE_UNKNOWN }},
		{"NonNTFS", func(p *policy) { p.filesystem = "exFAT" }},
		{"LongPath", func(p *policy) {}},
		{"ProbeFailure", func(p *policy) {}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			_, dir := fixture(t)
			rel := "file"
			data := []byte("must survive")
			if tc.name == "LongPath" {
				for len(filepath.Join(dir, rel)) < windows.MAX_PATH {
					rel = strings.Repeat("x", 48) + "/" + rel
				}
			}
			if tc.name == "OverQuota" {
				data = bytes.Repeat([]byte("x"), (1<<20)+1)
			}
			file := rel
			if tc.name == "DirectoryOverQuota" {
				data = bytes.Repeat([]byte("x"), 600<<10)
				file = rel + "/nested/child"
			}
			path := filepath.Join(dir, file)
			must(t, os.MkdirAll(filepath.Dir(path), 0700))
			must(t, os.WriteFile(path, data, 0600))
			orig, err := os.Stat(path)
			must(t, err)
			target := testTarget{filepath.Join(dir, rel), orig.Size()}
			if tc.name == "DirectoryOverQuota" {
				other := filepath.Join(dir, rel, "sibling")
				must(t, os.WriteFile(other, data, 0600))
				sibling, err := os.Stat(other)
				must(t, err)
				target.bytes += sibling.Size()
				defer unchanged(t, other, sibling, data)
			}
			called := false
			p := policyFunc(func(d, v string) (policy, error) {
				called = true
				p := policy{driveType: windows.DRIVE_FIXED, filesystem: "NTFS", maxCapacityMB: 64}
				tc.change(&p)
				if tc.name == "ProbeFailure" {
					return p, os.ErrPermission
				}
				return p, nil
			})
			err = withReservation(p, target, func() error { t.Fatal("Shell invoked"); return nil })
			if !errors.Is(err, files.RecycleUnavailable) || called != (tc.name != "LongPath") {
				t.Fatalf("not refused before Shell: %v", err)
			}
			unchanged(t, path, orig, data)
		})
	}
}

func TestPreDeleteNonRecycleAbort(t *testing.T) {
	_, dir := fixture(t)
	data := []byte("predelete")
	path := filepath.Join(dir, "item")
	must(t, os.WriteFile(path, data, 0600))
	old, err := os.Stat(path)
	must(t, err)
	s := &sink{}
	for _, flags := range []uint32{0, 2, tsfMoveAsCopyDelete, tsfDeleteRecycleIfPossible | tsfMoveAsCopyDelete} {
		if hr := preDelete(s, flags, &shellItem{}); hr != eAbort || s.pre {
			t.Fatalf("unsafe flags %#x hr=%#x", flags, hr)
		}
	}
	unchanged(t, path, old, data)
}

func TestConcurrentQuotaReservation(t *testing.T) {
	dir := t.TempDir()
	const size = 600 << 10
	first := testTarget{filepath.Join(dir, "first"), size}
	second := testTarget{filepath.Join(dir, "second"), size}
	for _, target := range []testTarget{first, second} {
		must(t, os.WriteFile(target.name, make([]byte, size), 0600))
	}
	p := policyFunc(func(string, string) (policy, error) {
		return policy{driveType: windows.DRIVE_FIXED, filesystem: "NTFS", maxCapacityMB: 1}, nil
	})
	entered, release := make(chan struct{}), make(chan struct{})
	done := make(chan error, 1)
	go func() {
		done <- withReservation(p, first, func() error {
			close(entered)
			<-release
			return nil
		})
	}()
	select {
	case err := <-done:
		t.Fatalf("first reservation failed: %v", err)
	case <-entered:
	}
	calls := 0
	submit := func() error { calls++; return nil }
	err := withReservation(p, second, submit)
	close(release)
	must(t, <-done)
	if err != files.RecycleUnavailable || calls != 0 {
		t.Fatalf("quota overcommit: calls=%d err=%v", calls, err)
	}
	must(t, withReservation(p, second, submit))
	if calls != 1 {
		t.Fatal("reservation not released on completion")
	}
	if err := withReservation(p, first, func() error { return files.RecycleUnavailable }); err != files.RecycleUnavailable {
		t.Fatalf("cancel: %v", err)
	}
	must(t, withReservation(p, second, submit))
	t.Log("1 MiB budget, competing 600 KiB target refused while held, admitted after release")
}
