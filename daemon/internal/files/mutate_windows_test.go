package files

import (
	"bytes"
	"crypto/sha256"
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"golang.org/x/sys/windows"
)

func assertFile(t *testing.T, path string, b []byte) {
	t.Helper()
	got, err := os.ReadFile(path)
	must(t, err)
	if !bytes.Equal(got, b) {
		t.Fatal("unexpected content")
	}
}

func TestOrganizeAndPublish(t *testing.T) {
	r, dir := fixture(t)
	dest := t.TempDir()
	must(t, r.Add("second", dest, full))
	payload := bytes.Repeat([]byte("verified"), 32000)
	sum := sha256.Sum256(payload)
	size := int64(len(payload))
	must(t, r.Mkdir(device, Path("main", "nested")))
	upload := Path("main", "nested/input")
	want(t, r.Upload(device, upload, bytes.NewReader(payload), size, [32]byte{}), DigestMismatch)
	want(t, r.Upload(device, upload, bytes.NewReader(payload), size-1, sum), DigestMismatch)
	want(t, r.Upload(device, upload, bytes.NewReader(payload), size+1, sum), DigestMismatch)
	entries, err := os.ReadDir(filepath.Join(dir, "nested"))
	must(t, err)
	if len(entries) != 0 {
		t.Fatal("failed upload leaked staging file")
	}
	must(t, r.Upload(device, upload, bytes.NewReader(payload), size, sum))
	want(t, r.Upload(device, upload, strings.NewReader("x"), 1, sha256.Sum256([]byte("x"))), AccessDenied)
	entry, err := r.Stat(device, upload)
	must(t, err)
	copied := Path("second", "copy")
	must(t, r.Copy(device, ID(entry.FileID), copied))
	assertFile(t, filepath.Join(dest, "copy"), payload)
	want(t, r.Move(device, upload, copied), AccessDenied)
	assertFile(t, filepath.Join(dir, "nested", "input"), payload)
	must(t, r.Rename(device, ID(entry.FileID), Path("main", "nested/renamed")))
	_, err = r.Stat(device, ID(entry.FileID))
	want(t, err, VersionMismatch)
	must(t, r.Move(device, Path("main", "nested/renamed"), Path("second", "moved")))
	assertFile(t, filepath.Join(dest, "moved"), payload)
	if _, err := os.Stat(filepath.Join(dir, "nested", "renamed")); !os.IsNotExist(err) {
		t.Fatal("source not moved")
	}
	must(t, r.Copy(device, copied, upload))
	want(t, r.Rename(device, Path("main", "nested"), Path("main", "folder")), AccessDenied)
	assertFile(t, filepath.Join(dir, "nested", "input"), payload)
	must(t, r.Copy(device, Path("main", "nested"), Path("second", "tree")))
	assertFile(t, filepath.Join(dest, "tree", "input"), payload)
	results, err := r.Search(t.Context(), device, Path("main", ""), "INPU")
	must(t, err)
	if len(results) != 1 || results[0].Name != "input" {
		t.Fatal("expected recursive match")
	}
}

func TestRootMutationGuards(t *testing.T) {
	r, _ := fixture(t)
	root := Path("main", "")
	e, err := r.Stat(device, root)
	must(t, err)
	dest := Path("main", "name")
	for _, bad := range []Target{root, ID(e.FileID)} {
		want(t, r.Mkdir(device, bad), InvalidPath)
		want(t, r.Upload(device, bad, strings.NewReader(""), 0, sha256.Sum256(nil)), InvalidPath)
		want(t, r.Rename(device, bad, dest), InvalidPath)
		want(t, r.Copy(device, bad, dest), InvalidPath)
		want(t, r.Move(device, bad, dest), InvalidPath)
		want(t, r.WithRecycleTarget(device, bad, func(*RecycleTarget) error { t.Fatal("root passed"); return nil }), InvalidPath)
	}
}

func TestReadOnlyAndEndpointPermissions(t *testing.T) {
	r, dir := fixture(t)
	restricted := filepath.Join(dir, "private")
	must(t, os.Mkdir(restricted, 0700))
	must(t, os.WriteFile(filepath.Join(restricted, "secret"), []byte("input"), 0600))
	must(t, os.WriteFile(filepath.Join(dir, "open"), []byte("input"), 0600))
	must(t, r.Add("readonly", restricted, Permissions{Browse: true, Stat: true, Preview: true}))
	for _, source := range []Target{Path("main", "private/secret"), Path("readonly", "secret")} {
		for _, op := range []func(string, Target, Target) error{r.Copy, r.Move, r.Rename} {
			want(t, op(device, source, Path("main", "to")), AccessDenied)
			want(t, op(device, Path("main", "open"), Path("main", "private/new")), AccessDenied)
		}
		want(t, r.WithRecycleTarget(device, source, func(*RecycleTarget) error { t.Fatal("readonly recycle"); return nil }), AccessDenied)
		_, err := r.OpenVerifiedReader(t.Context(), device, source, Download, nil)
		want(t, err, AccessDenied)
		reader, err := r.OpenVerifiedReader(t.Context(), device, source, Preview, nil)
		must(t, err)
		must(t, reader.Close())
	}
	want(t, r.Mkdir(device, Path("main", "private/new")), AccessDenied)
	want(t, r.Upload(device, Path("readonly", "new"), strings.NewReader(""), 0, sha256.Sum256(nil)), AccessDenied)
	want(t, r.Mkdir(device, Path("readonly", "new")), AccessDenied)
	ro := filepath.Join(dir, "file")
	must(t, os.WriteFile(ro, []byte("keep"), 0400))
	defer os.Chmod(ro, 0600)
	want(t, r.Move(device, Path("main", "file"), Path("main", "new")), AccessDenied)
	want(t, r.Move(device, Path("main", "open"), Path("main", "file")), AccessDenied)
	assertFile(t, ro, []byte("keep"))
}

func TestWindowsDestinationACL(t *testing.T) {
	r, dir := fixture(t)
	locked := filepath.Join(dir, "locked")
	must(t, os.Mkdir(locked, 0700))
	// This isolated directory remains listable but denies FILE_ADD_FILE and
	// FILE_ADD_SUBDIRECTORY, regardless of the permissions in the registry.
	user, err := windows.GetCurrentProcessToken().GetTokenUser()
	must(t, err)
	sid := user.User.Sid.String()
	sd, err := windows.SecurityDescriptorFromString("D:P(D;;0x6;;;" + sid + ")(A;;FA;;;" + sid + ")")
	must(t, err)
	acl, _, err := sd.DACL()
	must(t, err)
	must(t, windows.SetNamedSecurityInfo(locked, windows.SE_FILE_OBJECT, windows.DACL_SECURITY_INFORMATION|windows.PROTECTED_DACL_SECURITY_INFORMATION, nil, nil, acl, nil))
	must(t, os.WriteFile(filepath.Join(dir, "file"), []byte("source"), 0600))
	target := Path("main", "locked/new")
	want(t, r.Mkdir(device, target), AccessDenied)
	want(t, r.Copy(device, Path("main", "file"), target), AccessDenied)
	want(t, r.Move(device, Path("main", "file"), target), AccessDenied)
	assertFile(t, filepath.Join(dir, "file"), []byte("source"))
}

type onRead struct {
	read func()
	io.Reader
}

func (r *onRead) Read(b []byte) (int, error) {
	if r.read != nil {
		r.read()
		r.read = nil
	}
	return r.Reader.Read(b)
}

func TestRevocationDuringUpload(t *testing.T) {
	r, dir := fixture(t)
	src := &onRead{func() { must(t, r.Remove("main")) }, strings.NewReader("bytes")}
	want(t, r.Upload(device, Path("main", "file"), src, 5, sha256.Sum256([]byte("bytes"))), AccessDenied)
	entries, err := os.ReadDir(dir)
	must(t, err)
	if len(entries) != 0 {
		t.Fatal("revoked upload published or leaked temp file")
	}
}

// Exercise the production copy-verify-dispose path on the one approved
// scratch volume. Never manufacture or write to a second test drive.
func TestCrossVolumeMoveCommit(t *testing.T) {
	r, dir := fixture(t)
	src := filepath.Join(dir, "input")
	dst := filepath.Join(dir, "output")
	data := []byte("verified cross-volume payload")
	must(t, os.WriteFile(src, data, 0600))
	move := func(sum [32]byte) error {
		v := r.begin(device)
		defer v.close()
		o, err := v.target(Path("main", "input"), organize, read|del, shareRead)
		must(t, err)
		d, err := v.destination(Path("main", "output"), organize)
		must(t, err)
		return v.publish(d, o.File, o.version.Size, &sum, o.node, true)
	}
	want(t, move([32]byte{}), DigestMismatch)
	assertFile(t, src, data)
	if _, err := os.Stat(dst); !os.IsNotExist(err) {
		t.Fatal("published unverified copy")
	}
	must(t, move(sha256.Sum256(data)))
	if _, err := os.Stat(src); !os.IsNotExist(err) {
		t.Fatal("move source still exists")
	}
	assertFile(t, dst, data)
}
