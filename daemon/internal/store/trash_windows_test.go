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
	// Consecutive Windows clock reads can tie. ListTrash then sorts by ID.
	first, second := folder, b
	if folder.TaggedAt.Equal(b.TaggedAt) && b.ID < folder.ID {
		first, second = b, folder
	}
	if len(all) != 2 || all[0] != first || all[1] != second {
		t.Fatal(all)
	}
	paths, err := s.TrashPaths()
	must(err)
	if empty.Count() != 0 || paths.Count() != 2 || !paths.Hidden("music", "SUB/dir/file") || paths.Hidden("music", "subject/file") || paths.Hidden("movies", "sub/other") {
		t.Fatal("bad paths")
	}
	if !paths.HasUnder("movies", "SUB") || paths.HasUnder("movies", "su") || paths.HasUnder("movies", original.RelativePath) ||
		paths.HasUnder("music", "sub") || paths.HasUnder("MOVIES", "sub") || empty.HasUnder("movies", "sub") {
		t.Fatal("bad trash descendants")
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

func TestTrashPathMigrationAndIdentity(t *testing.T) {
	path := filepath.Join(t.TempDir(), "host.db")
	s, err := OpenHost(path)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = s.Close() }()
	must := func(err error) {
		t.Helper()
		if err != nil {
			t.Fatal(err)
		}
	}
	add(t, s, "phone")
	must(s.AddShare(Share{ID: "video"}))
	// Simulate the previous case-sensitive schema and existing duplicates.
	_, err = s.db.Exec(`DROP INDEX trash_path_key;
CREATE UNIQUE INDEX legacy_path_key ON trash_tags(share_id,relative_path);`)
	must(err)
	version := files.FileVersion{VolumeSerial: 1 << 63, FileID: "ab"}
	raw, err := crypto.Canonical(version)
	must(err)
	for i, rel := range []string{"süb/clip", "SÜB/CLIP"} {
		_, err = s.db.Exec("INSERT INTO trash_tags ("+trashColumns+") VALUES(?,?,?,?,?,?,?,?)",
			rel, "video", rel, filepath.Base(rel), false, string(raw), "phone", i+1)
		must(err)
	}
	must(s.Close())
	s, err = OpenHost(path)
	must(err)
	tags, err := s.ListTrash()
	must(err)
	if len(tags) != 1 || tags[0].ID != "SÜB/CLIP" {
		t.Fatal("migration must keep only the newest tag", tags)
	}
	tag := tags[0]
	tag.RelativePath, tag.Name = "Süb/Clip", "Clip"
	retry, err := s.TagTrash("phone", tag)
	must(err)
	if retry.ID != tag.ID {
		t.Fatal("same identity changed review ID")
	}
	tag.Version.VolumeSerial++
	replacement, err := s.TagTrash("phone", tag)
	must(err)
	if !crypto.ValidNonce(replacement.ID) || replacement.ID == retry.ID {
		t.Fatal("volume change reused ID")
	}
	must(s.DeleteTrashByPath("video", "sÜb/cLIP"))
	tags, err = s.ListTrash()
	must(err)
	if len(tags) != 0 {
		t.Fatal("case-insensitive cleanup failed", tags)
	}
}
