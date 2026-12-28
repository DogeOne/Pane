package files

import (
	"bytes"
	"errors"
	"os"
	"path/filepath"
	"testing"
	"unicode/utf16"

	"golang.org/x/sys/windows"
)

func TestPinnedReadRejectsRestoredMtime(t *testing.T) {
	r, dir := fixture(t)
	name := filepath.Join(dir, "input")
	original, changed := []byte("original"), []byte("modified")
	must(t, os.WriteFile(name, original, 0600))
	before, err := os.Stat(name)
	must(t, err)
	path := Path("main", "input")
	entry, err := r.Stat(device, path)
	must(t, err)
	unopened, err := r.Stat(device, path)
	must(t, err)
	buf := make([]byte, len(original))
	_, err = r.ReadRange(t.Context(), device, entry.FileID, entry.Version, 0, buf)
	must(t, err)
	if !bytes.Equal(buf, original) {
		t.Fatal("initial range mismatch")
	}
	reader, err := r.OpenVerifiedReader(t.Context(), device, ID(entry.FileID), Preview, &entry.Version)
	must(t, err)
	defer reader.Close()
	if err := os.WriteFile(name, changed, 0600); !errors.Is(err, windows.ERROR_SHARING_VIOLATION) {
		t.Fatalf("writer should be blocked while reader is live, got %v", err)
	}
	_, err = reader.ReadAt(buf, 0)
	must(t, err)
	if !bytes.Equal(buf, original) {
		t.Fatal("reader returned modified bytes")
	}
	must(t, reader.Close())
	// Keep the NTFS object, size and wire mtime exactly as before.
	f, err := os.OpenFile(name, os.O_WRONLY, 0)
	must(t, err)
	_, err = f.WriteAt(changed, 0)
	must(t, err)
	must(t, f.Close())
	must(t, os.Chtimes(name, before.ModTime(), before.ModTime()))
	fresh, err := r.Stat(device, path)
	must(t, err)
	if fresh.Version != entry.Version {
		t.Fatalf("wire version changed: %v vs %v", fresh.Version, entry.Version)
	}
	clear(buf)
	n, err := r.ReadRange(t.Context(), device, entry.FileID, entry.Version, 0, buf)
	want(t, err, FileIDExpired)
	if n != 0 {
		t.Fatal("closed reader returned data")
	}
	n, err = r.ReadRange(t.Context(), device, unopened.FileID, unopened.Version, 0, buf)
	want(t, err, VersionMismatch)
	if n != 0 || !bytes.Equal(buf, make([]byte, len(buf))) {
		t.Fatal("stale range returned data")
	}
	_, err = r.ReadRange(t.Context(), device, fresh.FileID, fresh.Version, 0, buf)
	must(t, err)
	if !bytes.Equal(buf, changed) {
		t.Fatal("new grant could not read current bytes")
	}
}

func TestDeniedSubtreeHidesTypes(t *testing.T) {
	r, dir := fixture(t)
	blocked := filepath.Join(dir, "Restricted Directory")
	must(t, os.Mkdir(blocked, 0700))
	external := t.TempDir()
	secret := filepath.Join(external, "outside")
	must(t, os.WriteFile(secret, []byte("private"), 0600))
	must(t, os.Link(secret, filepath.Join(blocked, "hardlink")))
	junction(t, filepath.Join(blocked, "junction"), external)
	ptr, _ := windows.UTF16PtrFromString(blocked)
	var b [32768]uint16
	n, err := windows.GetShortPathName(ptr, &b[0], uint32(len(b)))
	must(t, err)
	alias := filepath.Base(windows.UTF16ToString(b[:n]))
	must(t, r.Add("blocked", blocked, Permissions{}))
	for _, base := range []Target{Path("main", "Restricted Directory/"), Path("main", alias+"/"), Path("blocked", "")} {
		for _, leaf := range []string{"absent", "hardlink", "junction", "junction/outside", "file:ads", "NUL.txt"} {
			target := Path(base.ShareID, base.RelativePath+leaf)
			_, err := r.Stat(device, target)
			want(t, err, AccessDenied)
			_, err = r.SearchHit(device, target)
			want(t, err, AccessDenied)
			_, err = r.OpenVerifiedReader(t.Context(), device, target, Preview, nil)
			want(t, err, AccessDenied)
			want(t, r.Move(device, target, Path("main", "dest")), AccessDenied)
			want(t, r.Mkdir(device, target), AccessDenied)
			want(t, r.WithRecycleTarget(device, target, nil), AccessDenied)
		}
	}
	must(t, r.Remove("blocked"))
	for name, code := range map[string]Code{"hardlink": MultiHardlink, "junction": ReparsePoint, "file:ads": ADS, "NUL.txt": ReservedDOSDevice} {
		_, err := r.Stat(device, Path("main", "Restricted Directory/"+name))
		want(t, err, code)
	}
}

func TestDirectoryMoveRefusesLateChild(t *testing.T) {
	r, dir := fixture(t)
	src, dst := Path("main", "folder"), Path("main", "moved")
	must(t, r.Mkdir(device, src))
	must(t, r.Mkdir(device, Path("main", "folder/inner")))
	// A change below the top directory need not alter its own timestamps.
	v := r.begin(device)
	defer v.close()
	o, err := v.target(src, organize, read|del, shareRead)
	must(t, err)
	d, err := v.destination(dst, organize)
	must(t, err)
	unchanged, closeWatch, err := o.watchTree()
	must(t, err)
	defer closeWatch()
	snapshot, err := v.tree(o)
	must(t, err)
	if len(snapshot.entries) != 2 || !unchanged() {
		t.Fatal("expected an unchanged tree")
	}
	late := filepath.Join(dir, "folder", "inner", "late")
	data := []byte("must stay")
	must(t, os.WriteFile(late, data, 0600))
	must(t, v.stable()) // path and identity are still stable, membership is not
	want(t, v.commit(func() error { return o.rename(d.parent, d.name) }), AccessDenied)
	want(t, v.commit(func() error { return o.renameChecked(d.parent, d.name, unchanged) }), AccessDenied)
	assertFile(t, late, data)
	if _, err := os.Lstat(filepath.Join(dir, "moved")); !os.IsNotExist(err) {
		t.Fatal("late child was moved")
	}
}

func TestReadOnlyDescendantRefusesParentMutation(t *testing.T) {
	r, dir := fixture(t)
	leaf := filepath.Join(dir, "folder", "inner", "readonly")
	must(t, os.MkdirAll(filepath.Dir(leaf), 0700))
	data := []byte("unchanged")
	must(t, os.WriteFile(leaf, data, 0400))
	defer os.Chmod(leaf, 0600)
	src, dst := Path("main", "folder"), Path("main", "dest")
	for _, op := range []func(string, Target, Target) error{r.Copy, r.Move, r.Rename} {
		want(t, op(device, src, dst), AccessDenied)
	}
	want(t, r.WithRecycleTarget(device, src, func(*RecycleTarget) error { t.Fatal("reached Shell"); return nil }), AccessDenied)
	want(t, r.WithIsolatedRecycleTarget(device, src, func(*RecycleTarget) error { t.Fatal("unsafe tree prepared"); return nil }), AccessDenied)
	assertFile(t, leaf, data)
	entries, err := os.ReadDir(dir)
	must(t, err)
	if len(entries) != 1 {
		t.Fatal("published or staged read-only tree")
	}
}

func TestRecycleCandidateCountsNestedFiles(t *testing.T) {
	r, dir := fixture(t)
	parent := filepath.Join(dir, "tree")
	must(t, os.MkdirAll(filepath.Join(parent, "sub"), 0700))
	data := make([]byte, 600<<10)
	first, second := filepath.Join(parent, "first"), filepath.Join(parent, "sub", "second")
	must(t, os.WriteFile(first, data, 0600))
	must(t, os.WriteFile(second, data, 0600))
	err := r.WithIsolatedRecycleTarget(device, Path("main", "tree"), func(target *RecycleTarget) error {
		if target.Size() != 2*int64(len(data)) || target.PathLength() != len(utf16.Encode([]rune(second))) {
			t.Fatalf("incorrect recursive size or longest path: %d, %d", target.Size(), target.PathLength())
		}
		return RecycleUnavailable
	})
	want(t, err, RecycleUnavailable)
	assertFile(t, first, data)
	assertFile(t, second, data)
}

func TestLateReadOnlyAttributeBlocksCommit(t *testing.T) {
	r, dir := fixture(t)
	leaf := filepath.Join(dir, "folder", "child")
	must(t, os.Mkdir(filepath.Dir(leaf), 0700))
	must(t, os.WriteFile(leaf, []byte("before"), 0600))
	defer os.Chmod(leaf, 0600)
	v := r.begin(device)
	defer v.close()
	src, err := v.target(Path("main", "folder"), organize, read, shareRead)
	must(t, err)
	tree, err := v.tree(src)
	must(t, err)
	d, err := v.destination(Path("main", "dest"), organize)
	must(t, err)
	staged, err := v.stageBackup(src, tree, d.parent)
	must(t, err)
	defer staged.finish(false)
	must(t, os.Chmod(leaf, 0400))
	want(t, v.commit(func() error { return staged.restoreBackup(d.parent, d.name) }), AccessDenied)
	if _, err := os.Lstat(filepath.Join(dir, "dest")); !os.IsNotExist(err) {
		t.Fatal("published a tree after a child became read-only")
	}
}
