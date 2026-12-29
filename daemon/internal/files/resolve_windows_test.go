package files

import (
	"os"
	"path/filepath"
	"testing"
	"time"
)

func TestResolveSearchHit(t *testing.T) {
	r, root := fixture(t)
	paths := []string{"root/deep/a/clip.txt", "root/deep/b/clip.txt"}
	for _, rel := range paths {
		path := filepath.Join(root, rel)
		must(t, os.MkdirAll(filepath.Dir(path), 0700))
		must(t, os.WriteFile(path, []byte(rel), 0600))
	}
	hits, err := r.Search(t.Context(), device, Path("main", "root"), "clip")
	must(t, err)
	if len(hits) != 2 {
		t.Fatal(hits)
	}
	var q ResolveRequest
	seen := map[string]bool{}
	for _, e := range hits {
		q = ResolveRequest{"main", "root", e.FileID, e.Version}
		got, err := r.ResolveSearchHit(t.Context(), device, q, nil)
		must(t, err)
		if seen[got] || (got != paths[0] && got != paths[1]) {
			t.Fatal(got)
		}
		seen[got] = true
	}
	deny := func(d string, req ResolveRequest, trash *TrashPaths, code Code) {
		t.Helper()
		got, err := r.ResolveSearchHit(t.Context(), d, req, trash)
		if got != "" {
			t.Fatal(got)
		}
		want(t, err, code)
	}
	deny("other", q, nil, FileIDExpired)
	bad := q
	bad.ShareID = "other"
	deny(device, bad, nil, AccessDenied)
	for _, root := range []string{"roo", "root/elsewhere", paths[0], paths[1]} {
		bad = q
		bad.RootPath = root
		deny(device, bad, nil, AccessDenied)
	}
	bad = q
	bad.Version.Size++
	deny(device, bad, nil, VersionMismatch)
	var hidden TrashPaths
	hidden.Add("main", "ROOT/deep", true)
	deny(device, q, &hidden, AccessDenied)
	now := time.Now().Add(tokenTTL + time.Second)
	r.now = func() time.Time { return now }
	deny(device, q, nil, FileIDExpired)
}

func TestResolveRechecksOverlappingPermissionsAndTags(t *testing.T) {
	r, root := fixture(t)
	must(t, os.Mkdir(filepath.Join(root, "inner"), 0700))
	must(t, os.WriteFile(filepath.Join(root, "inner", "hit"), []byte("x"), 0600))
	must(t, r.Add("overlap", filepath.Join(root, "inner"), full))
	for _, p := range []Permissions{{Stat: true, Search: true}, {Stat: true, Browse: true}, full} {
		must(t, r.UpdatePermissions("overlap", p, nil))
		hit, err := r.Stat(device, Path("main", "inner/hit"))
		must(t, err)
		var trash TrashPaths
		if p == full {
			trash.Add("overlap", "hit", false)
		}
		_, err = r.ResolveSearchHit(t.Context(), device, ResolveRequest{"main", "", hit.FileID, hit.Version}, &trash)
		want(t, err, AccessDenied)
	}
}
