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
