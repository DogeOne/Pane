package files

import (
	"errors"
	"os"
	"path/filepath"
	"testing"
)

func TestTrashPathBoundary(t *testing.T) {
	r, dir := fixture(t)
	root, err := r.Stat(device, Path("main", ""))
	must(t, err)
	outside := t.TempDir()
	must(t, os.WriteFile(filepath.Join(outside, "file"), []byte("outside"), 0600))
	junction(t, filepath.Join(dir, "junction"), outside)
	must(t, os.WriteFile(filepath.Join(dir, "file"), []byte("original"), 0600))
	target := Path("main", "file")
	entry, err := r.Stat(device, target)
	must(t, err)
	for _, rel := range []string{"", "../file", "file:stream", "NUL.txt", "dir/../file", "junction/file", "junction", "C:/file", `..\file`} {
		if _, _, err := InspectTrash(dir, root.Version, rel); err == nil || errors.Is(err, os.ErrNotExist) {
			t.Errorf("unsafe path %q: %v", rel, err)
		}
		if _, err := r.CheckTrashTag(device, Path("main", rel), entry.Version); err == nil {
			t.Errorf("tagged %q", rel)
		}
	}
	if _, _, err := InspectTrash(dir, root.Version, "missing/child"); !errors.Is(err, os.ErrNotExist) {
		t.Fatal("cannot prune missing branch", err)
	}
	wrong := root.Version
	wrong.VolumeSerial++
	if _, _, err := InspectTrash(dir, wrong, "file"); err != AccessDenied {
		t.Fatal("accepted another root", err)
	}
	never := func(*RecycleTarget) error { t.Fatal("submitted an unverified path"); return nil }
	want(t, r.WithReviewedRecycleTarget(target, wrong, entry.Version, never), AccessDenied)
	stale := entry.Version
	stale.Size++
	want(t, r.WithReviewedRecycleTarget(target, root.Version, stale, never), VersionMismatch)
	must(t, os.WriteFile(filepath.Join(dir, "file:stream"), []byte("keep"), 0600))
	entry, err = r.Stat(device, target)
	must(t, err)
	want(t, r.WithReviewedRecycleTarget(target, root.Version, entry.Version, never), ADS)
	must(t, r.Add("restricted", dir, Permissions{Browse: true}))
	_, err = r.CheckTrashTag(device, target, entry.Version)
	want(t, err, AccessDenied)
	if r.CanRestoreTrash(device, target) || !r.CanBrowseTrash(device, target) {
		t.Fatal("wrong overlap permissions")
	}
	must(t, r.Remove("restricted"))
	must(t, r.Add("tags", dir, Permissions{Recycle: true}))
	_, err = r.CheckTrashTag(device, target, entry.Version)
	must(t, err)
	if !r.CanRestoreTrash(device, target) || r.CanBrowseTrash(device, target) {
		t.Fatal("browse and recycle must be independent")
	}
	r.BlockDevice(device)
	_, err = r.CheckTrashTag(device, target, entry.Version)
	want(t, err, AccessDenied)
	if r.CanRestoreTrash(device, target) {
		t.Fatal("blocked device authorized")
	}
}
