package recycle

import (
	"bytes"
	"crypto/rand"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"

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
			reg, dir := fixture(t)
			rel := "file"
			data := []byte("must survive")
			if tc.name == "LongPath" {
				for len(filepath.Join(dir, rel)) < windows.MAX_PATH {
					rel = strings.Repeat("x", 48) + "/" + rel
				}
			}
			if tc.name == "OverQuota" || tc.name == "DirectoryOverQuota" {
				data = bytes.Repeat([]byte("x"), (1<<20)+1)
			}
			file := rel
			if tc.name == "DirectoryOverQuota" {
				file = rel + "/nested/child"
			}
			path := filepath.Join(dir, file)
			must(t, os.MkdirAll(filepath.Dir(path), 0700))
			must(t, os.WriteFile(path, data, 0600))
			orig, err := os.Stat(path)
			must(t, err)
			called := false
			s := &sink{probe: policyFunc(func(d, v string) (policy, error) {
				called = true
				p := policy{driveType: windows.DRIVE_FIXED, filesystem: "NTFS", maxCapacityMB: 64}
				tc.change(&p)
				if tc.name == "ProbeFailure" {
					return p, os.ErrPermission
				}
				return p, nil
			})}
			rec, err := run(reg, device, files.Path("bin", rel), s)
			if !errors.Is(err, files.RecycleUnavailable) || rec != nil || s.vtable != nil ||
				called != (tc.name != "LongPath") {
				t.Fatalf("not refused before Shell: %v", err)
			}
			unchanged(t, path, orig, data)
		})
	}
}

func TestPreDeleteNonRecycleAbort(t *testing.T) {
	reg, dir := fixture(t)
	data := []byte("predelete")
	path := filepath.Join(dir, "item")
	must(t, os.WriteFile(path, data, 0600))
	old, err := os.Stat(path)
	must(t, err)
	err = reg.WithRecycleTarget(device, files.Path("bin", "item"), func(target *files.RecycleTarget) error {
		s := &sink{target: target}
		for _, flags := range []uint32{0, 2, tsfMoveAsCopyDelete, tsfDeleteRecycleIfPossible | tsfMoveAsCopyDelete} {
			if hr := preDelete(s, flags, &shellItem{}); hr != eAbort || s.pre {
				t.Fatalf("unsafe flags %#x hr=%#x", flags, hr)
			}
		}
		return files.RecycleUnavailable
	})
	if err != files.RecycleUnavailable {
		t.Fatalf("got %v", err)
	}
	unchanged(t, path, old, data)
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
	s := &sink{probe: policyFunc(func(d, v string) (policy, error) {
		p, err := systemProbe{}.inspect(d, v)
		calls++
		if calls > 1 {
			p.nukeOnDelete = true
		} // policy tightens between queue and PreDeleteItem
		return p, err
	})}
	rec, err := run(reg, device, files.Path("bin", name), s)
	if err != files.RecycleUnavailable || rec != nil || calls != 2 || !recycling(s.preFlags) || s.pre || s.post {
		t.Fatalf("expected real callback cancellation, calls=%d pre=%#x err=%v", calls, s.preFlags, err)
	}
	unchanged(t, path, orig, data)
	if len(binNames(t, dir, suffix)) != 0 {
		t.Fatal("aborted operation created bin item")
	}
	t.Logf("PreDeleteItem flags=%#x, policy change cancelled, original unchanged", s.preFlags)
}

func TestPostDeleteRequiresBinItem(t *testing.T) {
	s := &sink{pre: true}
	item := &shellItem{}
	if postDelete(s, tsfDeleteRecycleIfPossible, item, 0, nil) != eAbort ||
		postDelete(s, tsfDeleteRecycleIfPossible, item, 0x80004005, item) != eAbort ||
		postDelete(s, 0, item, 0, item) != eAbort || s.post || s.receipt != nil {
		t.Fatal("accepted an unconfirmed deletion")
	}
}

func TestAuthorizationBeforeShell(t *testing.T) {
	reg, dir := fixture(t)
	path := filepath.Join(dir, "file")
	data := []byte("original")
	must(t, os.WriteFile(path, data, 0600))
	stat, err := os.Stat(path)
	must(t, err)
	root, err := reg.Stat(device, files.Path("bin", ""))
	must(t, err)
	for _, target := range []files.Target{files.Path("bin", ""), files.ID(root.FileID)} {
		if _, err := Delete(reg, device, target); err != files.InvalidPath {
			t.Fatalf("root: %v", err)
		}
	}
	must(t, reg.Add("deny", dir, files.Permissions{Stat: true}))
	if _, err := Delete(reg, device, files.Path("bin", "file")); err != files.AccessDenied {
		t.Fatalf("authorization: %v", err)
	}
	unchanged(t, path, stat, data)
}
