package files

import (
	"errors"
	"io"
	"os"
	"path/filepath"
	"testing"
)

var full = Permissions{Browse: true, Search: true, Stat: true, Preview: true, Download: true, Upload: true, Organize: true, Recycle: true}

const device = "phone"

func must(t *testing.T, err error) {
	t.Helper()
	if err != nil {
		t.Fatal(err)
	}
}

func want(t *testing.T, err error, code Code) {
	t.Helper()
	if !errors.Is(err, code) {
		t.Fatalf("got %v, want %v", err, code)
	}
}

func fixture(t *testing.T) (*Registry, string) {
	t.Helper()
	dir := t.TempDir()
	r := NewRegistry()
	t.Cleanup(func() { _ = r.Close() })
	must(t, r.Add("main", dir, full))
	return r, dir
}

func TestLocalRootDiagnosticsAndCoveringShare(t *testing.T) {
	r, root := fixture(t)
	nested := filepath.Join(root, "nested")
	must(t, os.Mkdir(nested, 0700))
	must(t, r.Add("inner", nested, full))
	for _, tc := range []struct{ relative, parent string }{
		{"NESTED/missing", "inner"},
		{"nested-other/missing", "main"},
	} {
		path := filepath.Join(root, tc.relative)
		if reason := r.RestoreGranted("lost", path, full, "grant", FileVersion{}); reason != "missing" {
			t.Fatal(reason)
		}
		if id, _ := r.CoveringShare(path); id != tc.parent {
			t.Fatal("wrong parent", id)
		}
		want(t, r.Add("lost", path, full), AccessDenied)
	}
	private := t.TempDir()
	must(t, r.Protect(private))
	if reason := r.RestoreGranted("lost", private, full, "grant", FileVersion{}); reason != "access_denied" {
		t.Fatal(reason)
	}
	if id, _ := r.CoveringShare(filepath.Join(private, "child")); id != "" {
		t.Fatal("private root considered an active share")
	}
}

func TestA4VerifiedStreamAndRange(t *testing.T) {
	r, dir := fixture(t)
	must(t, os.WriteFile(filepath.Join(dir, "video.txt"), []byte("0123456789"), 0600))
	item := Path("main", "video.txt")
	entry, err := r.Stat(device, item)
	must(t, err)
	b := make([]byte, 4)
	n, err := r.ReadRange(t.Context(), device, entry.FileID, entry.Version, 8, b)
	if err != io.EOF || n != 2 || string(b[:n]) != "89" {
		t.Fatalf("tail got %d %q %v", n, b, err)
	}
	reader, err := r.OpenVerifiedReader(t.Context(), device, ID(entry.FileID), Download, &entry.Version)
	must(t, err)
	defer reader.Close()
	want(t, reader.ExternalReopen(), ExternalReopenUnsafe)
	input, writer := io.Pipe()
	go func() { _, err := io.Copy(writer, reader); writer.CloseWithError(err) }()
	data, err := io.ReadAll(input)
	must(t, err)
	if string(data) != "0123456789" {
		t.Fatalf("got %q", data)
	}
}

func TestUpdatePermissions(t *testing.T) {
	r, root := fixture(t)
	sub := filepath.Join(root, "sub")
	must(t, os.Mkdir(sub, 0700))
	must(t, os.WriteFile(filepath.Join(sub, "clip"), []byte("data"), 0600))
	must(t, r.Add("inner", sub, Permissions{Stat: true}))
	must(t, r.Protect(t.TempDir()))
	target := Path("main", "sub/clip")
	inner := Path("inner", "clip")
	for _, id := range []string{"", "unknown"} {
		want(t, r.UpdatePermissions(id, full, func() error {
			t.Fatal("persisted invalid share")
			return nil
		}), AccessDenied)
	}
	denied := func() {
		t.Helper()
		for _, path := range []Target{target, inner} {
			_, err := r.OpenVerifiedReader(t.Context(), device, path, Preview, nil)
			want(t, err, AccessDenied)
		}
	}
	denied()
	old := r.begin(device)
	defer old.close()
	var saved bool
	must(t, r.UpdatePermissions("inner", full, func() error { saved = true; return nil }))
	if !saved || old.current() || old.shares["inner"].Preview || r.PolicyFor(device).Err() != nil {
		t.Fatal("failed to publish an independent policy snapshot")
	}
	entry, err := r.Stat(device, target)
	must(t, err)
	active, err := r.OpenVerifiedReader(t.Context(), device, ID(entry.FileID), Preview, &entry.Version)
	must(t, err)
	defer active.Close()
	snapshot, err := r.OpenVerifiedReader(t.Context(), device, SnapshotID(entry.FileID), Preview, &entry.Version)
	must(t, err)
	defer snapshot.Close()
	epoch := r.PolicyFor(device)
	if err = r.UpdatePermissions("inner", Permissions{Stat: true}, func() error { return io.ErrShortWrite }); err != io.ErrShortWrite {
		t.Fatal(err)
	}
	if epoch.Err() != nil || r.PolicyFor(device) != epoch {
		t.Fatal("failed persistence changed policy")
	}
	_, err = active.ReadAt(make([]byte, 4), 0)
	must(t, err)
	must(t, r.UpdatePermissions("inner", Permissions{Stat: true}, nil))
	if epoch.Err() == nil {
		t.Fatal("stale epoch")
	}
	for _, reader := range []*VerifiedReader{active, snapshot} {
		select {
		case <-reader.Done():
		default:
			t.Fatal("reader survived overlapping policy change")
		}
		_, err = reader.ReadAt(make([]byte, 1), 0)
		want(t, err, AccessDenied)
	}
	_, err = r.Stat(device, ID(entry.FileID))
	want(t, err, FileIDExpired)
	denied()
	must(t, r.UpdatePermissions("main", Permissions{Stat: true}, nil))
	must(t, r.UpdatePermissions("inner", full, nil))
	denied()
	for _, s := range r.Shares() {
		if s.Preview {
			t.Fatal("overlap did not restrict share listing", s)
		}
	}
}
