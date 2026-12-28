package files

import (
	"bytes"
	"crypto/sha256"
	"errors"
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

func TestCreateOnlyRenameCollision(t *testing.T) {
	r, dir := fixture(t)
	target := Path("main", "claimed.txt")
	stage, err := r.BeginUpload(device, target, false)
	must(t, err)
	defer stage.Close()
	data := []byte("staged")
	must(t, stage.Append(data, 0))
	v := r.begin(device)
	defer v.close()
	d, err := v.destination(target, upload)
	must(t, err)
	// Force a competing create between the name check and kernel rename.
	taken := filepath.Join(dir, d.name)
	must(t, os.WriteFile(taken, []byte("winner"), 0600))
	if err := stage.tmp.renameHandle(d.parent, d.name); err != errNameCollision {
		t.Fatalf("kernel collision: %v", err)
	}
	name, err := stage.Publish(t.Context(), int64(len(data)), sha256.Sum256(data), nil)
	must(t, err)
	if name != "claimed (1).txt" {
		t.Fatal(name)
	}
	assertFile(t, taken, []byte("winner"))
	assertFile(t, filepath.Join(dir, name), data)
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
	folder, tree := Path("main", "folder"), Path("second", "tree")
	must(t, r.Rename(device, Path("main", "nested"), folder))
	assertFile(t, filepath.Join(dir, "folder", "input"), payload)
	want(t, r.Copy(device, folder, tree), AccessDenied)
	must(t, r.Move(device, folder, tree))
	assertFile(t, filepath.Join(dest, "tree", "input"), payload)
	results, err := r.Search(t.Context(), device, Path("second", ""), "INPU")
	must(t, err)
	if len(results) != 1 || results[0].Name != "input" {
		t.Fatal("expected recursive match")
	}
}

func TestDirectoryOrganize(t *testing.T) {
	r, dir := fixture(t)
	must(t, os.MkdirAll(filepath.Join(dir, "a", "sub"), 0700))
	must(t, os.Mkdir(filepath.Join(dir, "archive"), 0700))
	data := []byte("preserve identity")
	must(t, os.WriteFile(filepath.Join(dir, "a", "sub", "file"), data, 0600))
	for _, step := range []struct{ op, from, to string }{
		{"rename", "a", "folder"},
		{"move", "folder", "archive/moved"},
	} {
		src, dst := Path("main", step.from), Path("main", step.to)
		folder, err := r.Stat(device, src)
		must(t, err)
		child, err := r.Stat(device, Path("main", step.from+"/sub/file"))
		must(t, err)
		want(t, r.Copy(device, ID(folder.FileID), dst), AccessDenied)
		must(t, r.Organize(t.Context(), device, step.op, ID(folder.FileID), dst))
		if _, err := os.Lstat(filepath.Join(dir, step.from)); !os.IsNotExist(err) {
			t.Fatalf("old directory still visible: %v", err)
		}
		moved, err := r.Stat(device, dst)
		must(t, err)
		current, err := r.Stat(device, Path("main", step.to+"/sub/file"))
		must(t, err)
		if !moved.IsDirectory || !moved.Version.sameObject(folder.Version) || current.Version != child.Version {
			t.Fatal("directory or child replaced")
		}
		assertFile(t, filepath.Join(dir, step.to, "sub", "file"), data)
		for _, id := range []string{folder.FileID, child.FileID} {
			_, err := r.Stat(device, ID(id))
			want(t, err, VersionMismatch)
		}
	}
}

func TestDirectoryOrganizeGuards(t *testing.T) {
	r, dir := fixture(t)
	must(t, os.MkdirAll(filepath.Join(dir, "a", "sub"), 0700))
	must(t, os.Mkdir(filepath.Join(dir, "ab"), 0700))
	must(t, os.WriteFile(filepath.Join(dir, "ab", "keep"), []byte("winner"), 0600))
	src := Path("main", "a")
	for _, op := range []func(string, Target, Target) error{r.Move, r.Rename} {
		for _, dest := range []string{"A/a", "a/SUB/a", "a/sub"} {
			want(t, op(device, src, Path("main", dest)), InvalidPath)
		}
		want(t, op(device, src, Path("main", "AB")), AccessDenied)
		want(t, op(device, src, Path("main", "ab/keep")), AccessDenied)
	}
	assertFile(t, filepath.Join(dir, "ab", "keep"), []byte("winner"))
	must(t, r.Move(device, src, Path("main", "ab/a")))
}

func TestDirectoryOrganizeReparse(t *testing.T) {
	r, dir := fixture(t)
	outside := t.TempDir()
	src, dst := Path("main", "source"), Path("main", "dest")
	must(t, r.Mkdir(device, src))
	junction(t, filepath.Join(dir, "link"), outside)
	want(t, r.Rename(device, Path("main", "link"), dst), ReparsePoint)
	want(t, r.Move(device, src, Path("main", "link/new")), ReparsePoint)
	junction(t, filepath.Join(dir, "source", "child"), outside)
	want(t, r.Move(device, src, dst), ReparsePoint)
	if _, err := os.Lstat(filepath.Join(outside, "new")); !os.IsNotExist(err) {
		t.Fatal("followed junction")
	}
}

func TestDirectoryOrganizeCrossVolume(t *testing.T) {
	r, dir := fixture(t)
	src, dst := Path("main", "source"), Path("main", "dest")
	must(t, r.Mkdir(device, src))
	v := r.begin(device)
	defer v.close()
	o, err := v.target(src, organize, 0, shareAll)
	must(t, err)
	// Exercise the volume gate without touching another drive.
	o.path = strings.Replace(o.path, volume(o.path), "Volume{other}", 1)
	want(t, v.renameDirectory(o, dst, nil), AccessDenied)
	entries, err := os.ReadDir(dir)
	must(t, err)
	if len(entries) != 1 || entries[0].Name() != "source" {
		t.Fatal("staged or moved a directory across volumes")
	}
}

func TestDirectoryOrganizeNestedRoots(t *testing.T) {
	for _, kind := range []string{"readonly", "writable", "private"} {
		t.Run(kind, func(t *testing.T) {
			r, dir := fixture(t)
			root := filepath.Join(dir, "parent", "child", "root")
			must(t, os.MkdirAll(root, 0700))
			switch kind {
			case "readonly":
				must(t, r.Add(kind, root, Permissions{Browse: true}))
			case "writable":
				must(t, r.Add(kind, root, full))
			case "private":
				must(t, r.Protect(root))
				want(t, r.Move(device, Path("main", "parent/child/root"), Path("main", "exposed")), AccessDenied)
			}
			src, dst := Path("main", "PARENT"), Path("main", "renamed")
			want(t, r.Rename(device, src, dst), AccessDenied)
			want(t, r.Move(device, src, dst), AccessDenied)
			_, err := os.Stat(root)
			must(t, err)
		})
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

func denyDirectoryRights(t *testing.T, path, mask string) {
	t.Helper()
	original, err := windows.GetNamedSecurityInfo(path, windows.SE_FILE_OBJECT, windows.DACL_SECURITY_INFORMATION)
	must(t, err)
	old, _, err := original.DACL()
	must(t, err)
	user, err := windows.GetCurrentProcessToken().GetTokenUser()
	must(t, err)
	sid := user.User.Sid.String()
	sd, err := windows.SecurityDescriptorFromString("D:P(D;;" + mask + ";;;" + sid + ")(A;;FA;;;" + sid + ")")
	must(t, err)
	acl, _, err := sd.DACL()
	must(t, err)
	must(t, windows.SetNamedSecurityInfo(path, windows.SE_FILE_OBJECT, windows.DACL_SECURITY_INFORMATION|windows.PROTECTED_DACL_SECURITY_INFORMATION, nil, nil, acl, nil))
	t.Cleanup(func() {
		must(t, windows.SetNamedSecurityInfo(path, windows.SE_FILE_OBJECT, windows.DACL_SECURITY_INFORMATION|windows.UNPROTECTED_DACL_SECURITY_INFORMATION, nil, nil, old, nil))
	})
}

func TestDirectoryOrganizeSourceAccess(t *testing.T) {
	r, dir := fixture(t)
	src, dst := Path("main", "folder"), Path("main", "new")
	must(t, r.Mkdir(device, src))
	path := filepath.Join(dir, "folder")
	must(t, os.Chmod(path, 0400))
	defer os.Chmod(path, 0700)
	want(t, r.Rename(device, src, dst), AccessDenied)
	must(t, os.Chmod(path, 0700))
	denyDirectoryRights(t, path, "0x10001") // DELETE and FILE_LIST_DIRECTORY
	want(t, r.Move(device, src, dst), AccessDenied)
	_, err := os.Stat(path)
	must(t, err)
}

func TestDirectoryOrganizePinnedReader(t *testing.T) {
	r, dir := fixture(t)
	src, dst := Path("main", "folder"), Path("main", "new")
	must(t, r.Mkdir(device, src))
	must(t, os.WriteFile(filepath.Join(dir, "folder", "file"), []byte("data"), 0600))
	entry, err := r.Stat(device, Path("main", "folder/file"))
	must(t, err)
	reader, err := r.OpenVerifiedReader(t.Context(), device, ID(entry.FileID), Preview, &entry.Version)
	must(t, err)
	defer reader.Close()
	want(t, r.Move(device, src, dst), AccessDenied)
	data, err := io.ReadAll(reader)
	must(t, err)
	if string(data) != "data" {
		t.Fatal("pinned reader changed")
	}
	must(t, reader.Close())
	must(t, r.Move(device, src, dst))
}

func TestWindowsDestinationACL(t *testing.T) {
	r, dir := fixture(t)
	locked := filepath.Join(dir, "locked")
	must(t, os.Mkdir(locked, 0700))
	// This isolated directory remains listable but denies FILE_ADD_FILE and
	// FILE_ADD_SUBDIRECTORY, regardless of the permissions in the registry.
	denyDirectoryRights(t, locked, "0x6")
	must(t, os.WriteFile(filepath.Join(dir, "file"), []byte("source"), 0600))
	target := Path("main", "locked/new")
	want(t, r.Mkdir(device, target), AccessDenied)
	want(t, r.Copy(device, Path("main", "file"), target), AccessDenied)
	want(t, r.Move(device, Path("main", "file"), target), AccessDenied)
	must(t, r.Mkdir(device, Path("main", "folder")))
	want(t, r.Move(device, Path("main", "folder"), target), AccessDenied)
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

func TestDirectoryCopyCreatesNoStagingTree(t *testing.T) {
	r, dir := fixture(t)
	src, dst := Path("main", "source"), Path("main", "dest")
	must(t, r.Mkdir(device, src))
	path := filepath.Join(dir, "source", "child")
	data := []byte("only the verified file")
	must(t, os.WriteFile(path, data, 0600))
	entry, err := r.Stat(device, src)
	must(t, err)
	// Observe even a transient staging directory that could admit an
	// unchecked same-user insertion before a whole-directory rename.
	watch, err := windows.FindFirstChangeNotification(dir, true, windows.FILE_NOTIFY_CHANGE_DIR_NAME|windows.FILE_NOTIFY_CHANGE_FILE_NAME)
	must(t, err)
	defer windows.FindCloseChangeNotification(watch)
	for _, from := range []Target{src, ID(entry.FileID)} {
		want(t, r.Copy(device, from, dst), AccessDenied)
	}
	state, err := windows.WaitForSingleObject(watch, 0)
	must(t, err)
	if state != uint32(windows.WAIT_TIMEOUT) {
		t.Fatal("created a staging object or destination for a directory copy")
	}
	if _, err := os.Lstat(filepath.Join(dir, "dest")); !os.IsNotExist(err) {
		t.Fatal("directory published")
	}
	assertFile(t, path, data)

	// The same destination remains usable for a verified single file.
	must(t, r.Copy(device, Path("main", "source/child"), dst))
	must(t, r.Move(device, dst, Path("main", "moved")))
	must(t, r.Rename(device, Path("main", "moved"), Path("main", "renamed")))
	assertFile(t, filepath.Join(dir, "renamed"), data)
}

func TestDeniedParentHidesDestinationShareBoundary(t *testing.T) {
	r, dir := fixture(t)
	denied := filepath.Join(dir, "denied")
	leaf := filepath.Join(denied, "child", "leaf")
	must(t, os.MkdirAll(leaf, 0700))
	must(t, os.Mkdir(filepath.Join(denied, "ordinary"), 0700))
	data := []byte("input")
	must(t, os.WriteFile(filepath.Join(dir, "source"), data, 0600))
	must(t, r.Add("leaf", leaf, Permissions{}))
	must(t, r.Add("denied", denied, Permissions{}))
	check := func(dest Target, code Code) {
		t.Helper()
		want(t, r.Mkdir(device, dest), code)
		want(t, r.Upload(device, dest, bytes.NewReader(data), int64(len(data)), sha256.Sum256(data)), code)
		want(t, r.Copy(device, Path("main", "source"), dest), code)
	}
	for _, name := range []string{"absent", "ordinary", "child"} {
		check(Path("main", "denied/"+name), AccessDenied)
		check(Path("denied", name), AccessDenied)
	}
	must(t, r.Remove("denied"))
	check(Path("main", "denied/child"), InvalidPath)
	if _, err := os.Lstat(filepath.Join(denied, "absent")); !os.IsNotExist(err) {
		t.Fatal("created a denied sibling")
	}
}

func TestSingleFileStagingExcludesWriters(t *testing.T) {
	r, dir := fixture(t)
	data := []byte("verified")
	src := &onRead{Reader: bytes.NewReader(data)}
	src.read = func() {
		temp, err := filepath.Glob(filepath.Join(dir, stagePrefix+"*"))
		must(t, err)
		if len(temp) != 1 {
			t.Fatalf("expected one staging file, got %d", len(temp))
		}
		// Share all existing rights in the second open. A refusal must be
		// due to the staging handle's share mode, not the caller's.
		ptr, err := windows.UTF16PtrFromString(temp[0])
		must(t, err)
		for _, access := range []uint32{read, windows.FILE_WRITE_DATA, del} {
			h, err := windows.CreateFile(ptr, access, shareAll, nil, windows.OPEN_EXISTING, windows.FILE_ATTRIBUTE_NORMAL, 0)
			if err == nil {
				must(t, windows.CloseHandle(h))
			}
			if access == read {
				must(t, err)
			} else if !errors.Is(err, windows.ERROR_SHARING_VIOLATION) {
				t.Fatalf("access %#x: expected sharing violation, got %v", access, err)
			}
		}
	}
	must(t, r.Upload(device, Path("main", "item"), src, int64(len(data)), sha256.Sum256(data)))
	assertFile(t, filepath.Join(dir, "item"), data)
}
