package recycle

import (
	"os"
	"path/filepath"
	"testing"

	"pane/daemon/internal/files"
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

func TestPostDeleteRequiresBinItem(t *testing.T) {
	s := &sink{pre: true}
	item := &shellItem{}
	if postDelete(s, tsfDeleteRecycleIfPossible, item, 0, nil) != eAbort ||
		postDelete(s, tsfDeleteRecycleIfPossible, item, 0x80004005, item) != eAbort ||
		postDelete(s, 0, item, 0, item) != eAbort || s.post || s.receipt != nil {
		t.Fatal("accepted an unconfirmed deletion")
	}
}

func TestMoveToWindowsBinRefusesUnsafePaths(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "item")
	data := []byte("keep both streams")
	must(t, os.WriteFile(path, data, 0600))
	must(t, os.WriteFile(path+":extra", []byte("extra"), 0600))
	info, err := os.Stat(path)
	must(t, err)
	for _, unsafe := range []string{"item", dir + `\..\escape`, dir + `\CON.txt`, path + ":extra", path} {
		if err := MoveToWindowsBin(unsafe); err == nil {
			t.Fatal("unsafe Shell submission", unsafe)
		}
	}
	unchanged(t, path, info, data)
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

func TestLiveShareRecycleNeverCallsShell(t *testing.T) {
	for _, directory := range []bool{false, true} {
		name := "file"
		if directory {
			name = "folder"
		}
		t.Run(name, func(t *testing.T) {
			reg, dir := fixture(t)
			file := filepath.Join(dir, name)
			if directory {
				file = filepath.Join(file, "inner", "child")
				must(t, os.MkdirAll(filepath.Dir(file), 0700))
			}
			data := []byte("live content")
			must(t, os.WriteFile(file, data, 0600))
			old, err := os.Stat(file)
			must(t, err)
			source := files.Path("bin", name)
			entry, err := reg.Stat(device, source)
			must(t, err)
			calls := 0
			for _, target := range []files.Target{source, files.ID(entry.FileID)} {
				err := reg.WithRecycleTarget(device, target, func(*files.RecycleTarget) error { calls++; return nil })
				if err != files.RecycleUnavailable || calls != 0 {
					t.Fatalf("err=%v, Shell submissions=%d", err, calls)
				}
				receipt, err := Delete(reg, device, target)
				if err != files.RecycleUnavailable || receipt != nil {
					t.Fatalf("unexpected delete result: %v, %v", receipt, err)
				}
				unchanged(t, file, old, data)
			}
			entries, err := os.ReadDir(dir)
			must(t, err)
			if len(entries) != 1 || entries[0].Name() != name {
				t.Fatal("live refusal touched directory")
			}
			t.Logf("Shell submissions=%d, original identity, timestamp and bytes unchanged", calls)
		})
	}
}
