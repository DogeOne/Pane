package store

import (
	"database/sql"
	"errors"
	"path/filepath"
	"testing"
	"time"

	"pane/daemon/internal/crypto"
	"pane/daemon/internal/files"
)

func TestTrashStorage(t *testing.T) {
	path := filepath.Join(t.TempDir(), "host.db")
	s, err := OpenHost(path)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = s.Close() }()
	add(t, s, "a")
	add(t, s, "b")
	must := func(err error) {
		t.Helper()
		if err != nil {
			t.Fatal(err)
		}
	}
	for _, id := range []string{"movies", "music"} {
		must(s.AddShare(Share{ID: id}))
	}
	original := TrashTag{ShareID: "movies", RelativePath: "sub/clip.mp4", Name: "clip.mp4", Version: files.FileVersion{VolumeSerial: 1 << 63, FileID: "ab", Size: 200, MtimeUnixNano: time.Now().UnixNano()}}
	_, err = s.TagTrash("unknown", original)
	if err != files.AccessDenied {
		t.Fatal(err)
	}
	_, err = s.TagTrash("a", TrashTag{ShareID: "unknown", RelativePath: "x"})
	if err != files.AccessDenied {
		t.Fatal(err)
	}
	empty, err := s.TrashPaths()
	must(err)
	a, err := s.TagTrash("a", original)
	must(err)
	if !crypto.ValidNonce(a.ID) || a.TaggedAt.Location() != time.UTC || a.TaggedByDevice != "a" {
		t.Fatal(a)
	}
	original.Version.Size++
	b, err := s.TagTrash("b", original)
	must(err)
	got, err := s.GetTrash(a.ID)
	must(err)
	if got != b || b.ID != a.ID || got.Version != original.Version || b.TaggedByDevice != "b" || b.TaggedAt.Before(a.TaggedAt) {
		t.Fatal(got, b)
	}
	var raw string
	must(s.db.QueryRow("SELECT file_version_json FROM trash_tags WHERE id=?", a.ID).Scan(&raw))
	want, err := crypto.Canonical(original.Version)
	must(err)
	if raw != string(want) {
		t.Fatal("noncanonical version", raw)
	}
	folder, err := s.TagTrash("a", TrashTag{ShareID: "music", RelativePath: "sub", Name: "sub", IsDirectory: true})
	must(err)
	all, err := s.ListTrash()
	must(err)
	if len(all) != 2 || all[0] != folder || all[1] != b {
		t.Fatal(all)
	}
	paths, err := s.TrashPaths()
	must(err)
	if empty.Count() != 0 || paths.Count() != 2 || !paths.Hidden("music", "SUB/dir/file") || paths.Hidden("music", "subject/file") || paths.Hidden("movies", "sub/other") {
		t.Fatal("bad paths")
	}
	must(s.RevokeDevice("a"))
	if _, err = s.TagTrash("a", original); err != files.AccessDenied {
		t.Fatal("revoked retag", err)
	}
	must(s.Close())
	s, err = OpenHost(path)
	must(err)
	must(s.RemoveShare("music"))
	if _, err = s.GetTrash(folder.ID); !errors.Is(err, sql.ErrNoRows) {
		t.Fatal("stale tag", err)
	}
	paths, err = s.TrashPaths()
	must(err)
	if paths.Count() != 1 || !paths.Hidden("movies", original.RelativePath) {
		t.Fatal("lost unrelated tag")
	}
	must(s.DeleteTrashByPath("movies", original.RelativePath))
	next, err := s.TagTrash("b", original)
	must(err)
	if next.ID == b.ID {
		t.Fatal("reused removed ID")
	}
	must(s.DeleteTrash(next.ID))
	all, err = s.ListTrash()
	must(err)
	if all == nil || len(all) != 0 {
		t.Fatal(all)
	}
	paths, err = s.TrashPaths()
	must(err)
	if paths.Count() != 0 {
		t.Fatal("stale paths")
	}
}
