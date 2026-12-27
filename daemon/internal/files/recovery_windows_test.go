package files

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"golang.org/x/sys/windows"
)

// WithIsolatedRecycleTarget exists only in the files test binary. The
// external integration tests can exercise real Shell calls on t.TempDir
// fixtures without adding an opt-in or a bypass to a production registry.
func (r *Registry) WithIsolatedRecycleTarget(device string, target Target, fn func(*RecycleTarget) error) error {
	v := r.begin(device)
	defer v.close()
	rt, err := v.recycleCandidate(target, shareRead|windows.FILE_SHARE_DELETE)
	if err != nil {
		return err
	}
	defer rt.finish()
	return fn(rt)
}

func TestUnconfirmedRecycleRollback(t *testing.T) {
	for _, folder := range []bool{false, true} {
		name := "file"
		if folder {
			name = "folder"
		}
		t.Run(name, func(t *testing.T) {
			r, dir := fixture(t)
			if !strings.EqualFold(filepath.VolumeName(dir), "D:") {
				t.Skip("requires the isolated D: test area")
			}
			src := filepath.Join(dir, name)
			file := src
			if folder {
				file = filepath.Join(src, "inner", "content")
			}
			data := []byte("independent rollback")
			must(t, os.MkdirAll(filepath.Dir(file), 0700))
			must(t, os.WriteFile(file, data, 0600))
			err := r.WithIsolatedRecycleTarget(device, Path("main", name), func(rt *RecycleTarget) error {
				must(t, rt.Protect())
				// Even with broad permissions, neither the private copy nor any of
				// its children are visible in browse results or usable as a target.
				entries, err := r.Browse(t.Context(), device, Path("main", ""))
				must(t, err)
				if len(entries) != 1 || entries[0].Name != name {
					t.Fatal("private copy disclosed")
				}
				_, leaf := split(rt.safeguard.copies.nodes[0].path)
				_, err = r.Stat(device, Path("main", leaf))
				want(t, err, AccessDenied)
				must(t, rt.Arm(rt.Path()))
				// Simulate losing the original name after PreDeleteItem, with no
				// positive bin receipt. The original bytes are never destroyed.
				must(t, os.Rename(src, src+".elsewhere"))
				return RecycleUnavailable
			})
			want(t, err, RecycleUnavailable)
			assertFile(t, file, data)
			items, err := os.ReadDir(dir)
			must(t, err)
			if len(items) != 2 {
				t.Fatal("unexpected staging residue")
			}
		})
	}
}

func TestRecycleRechecksIdentity(t *testing.T) {
	r, dir := fixture(t)
	if !strings.EqualFold(filepath.VolumeName(dir), "D:") {
		t.Skip("requires the isolated D: test area")
	}
	src := filepath.Join(dir, "input")
	must(t, os.WriteFile(src, []byte("original"), 0600))
	err := r.WithIsolatedRecycleTarget(device, Path("main", "input"), func(rt *RecycleTarget) error {
		must(t, rt.Protect())
		must(t, os.Rename(src, src+".old"))
		must(t, os.WriteFile(src, []byte("replaced"), 0600))
		return rt.Arm(rt.Path())
	})
	want(t, err, RecycleUnavailable)
	assertFile(t, src, []byte("replaced"))
	assertFile(t, src+".old", []byte("original"))
	items, err := os.ReadDir(dir)
	must(t, err)
	if len(items) != 2 {
		t.Fatal("unpublished copy not retired")
	}
}

// Check the lower-level copy/verification routine on an isolated tree.
// Registry.Move refuses live directories, including across volumes.
func TestCrossVolumeDirectoryCommit(t *testing.T) {
	r, dir := fixture(t)
	src := filepath.Join(dir, "input")
	dst := filepath.Join(dir, "output")
	data := []byte("directory copy")
	must(t, os.MkdirAll(filepath.Join(src, "sub"), 0700))
	must(t, os.WriteFile(filepath.Join(src, "sub", "file"), data, 0600))
	v := r.begin(device)
	defer v.close()
	o, err := v.target(Path("main", "input"), organize, read|del, shareRead)
	must(t, err)
	d, err := v.destination(Path("main", "output"), organize)
	must(t, err)
	must(t, v.copyDirectory(o, d, true))
	v.close()
	assertFile(t, filepath.Join(dst, "sub", "file"), data)
	if _, err := os.Stat(src); !os.IsNotExist(err) {
		t.Fatal("source was not moved")
	}
}
