package files

import (
	"context"
	"encoding/json"
	"io"
	"math"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"golang.org/x/sys/windows"
)

func TestInvalidTargets(t *testing.T) {
	r, _ := fixture(t)
	for code, paths := range map[Code][]string{
		InvalidPath:       {"../escape", "folder/../../escape", "name/../file", "/absolute", "C:/Windows", "C:\\host", "x\\file", `\\?\D:\host`, `\\.\PhysicalDrive0`, `\\host\share`, "//host/share", "a//b", "a/", "./a", "a/.", "a/..", "ends.", "dir /child", "tab\t", "new\nline", "\x00", "\x7f", "wild*card", "<a>", "\"", "a|b", "?name", "\xff"},
		ReservedDOSDevice: {"CON", "con", "NUL.txt", "a/AuX.txt", "prn", "COM1", "LPT9.log", "COM¹", "lpt³.txt", "CON .ext", "conout$"},
		ADS:               {"file.txt:secret", "dir:file/child", "file::$DATA", ":index"},
	} {
		for _, name := range paths {
			if _, err := r.Stat(device, Path("main", name)); err != code {
				t.Errorf("stat %q got %v want %s", name, err, code)
			}
			if err := r.Mkdir(device, Path("main", name)); err != code {
				t.Errorf("mkdir %q got %v want %s", name, err, code)
			}
		}
	}
	for _, name := range []string{"com0", "com10.pdf", "lpt99", "nested/合法文件名.txt", ".gitignore"} {
		must(t, validate(name, true))
	}
	for _, target := range []Target{{}, {ShareID: "../main"}, {ShareID: "main", FileID: "id"}, {FileID: "\\device"}, {FileID: "id", RelativePath: "path"}} {
		_, err := r.Stat(device, target)
		want(t, err, InvalidPath)
	}
}

func junction(t *testing.T, path, dir string) {
	t.Helper()
	out, err := exec.Command("cmd.exe", "/D", "/C", "mklink", "/J", path, dir).CombinedOutput()
	if err != nil {
		t.Fatalf("mklink /J %v: %s", err, out)
	}
}

func TestJunctionLinksAndStreams(t *testing.T) {
	r, dir := fixture(t)
	outside := t.TempDir()
	secret := filepath.Join(outside, "outside.txt")
	must(t, os.WriteFile(secret, []byte("outside"), 0600))
	j := filepath.Join(dir, "junction")
	junction(t, j, outside)
	want(t, r.Add("bad", j, full), ReparsePoint)
	want(t, r.Add("bad", filepath.Join(j, "below"), full), ReparsePoint)
	want(t, r.Add("bad", secret, full), InvalidPath)
	want(t, r.Add("bad", filepath.Join(dir, "missing"), full), AccessDenied)
	must(t, os.Link(secret, filepath.Join(dir, "linked")))
	must(t, os.WriteFile(filepath.Join(dir, "file.txt"), []byte("safe"), 0600))
	must(t, os.WriteFile(filepath.Join(dir, "file.txt:secret"), []byte("ads"), 0600))
	cases := map[string]Code{"junction": ReparsePoint, "junction/outside.txt": ReparsePoint, "linked": MultiHardlink, "file.txt:secret": ADS}
	if err := os.Symlink(secret, filepath.Join(dir, "symlink")); err == nil {
		cases["symlink"] = ReparsePoint
		t.Log("file symlink available")
	} else {
		t.Log("file symlink unavailable; junction exercised")
	}
	for rel, code := range cases {
		target := Path("main", rel)
		entries, err := r.Browse(t.Context(), device, target)
		want(t, err, code)
		if len(entries) != 0 {
			t.Error("unsafe listing")
		}
		rd, err := r.OpenVerifiedReader(t.Context(), device, target, Preview, nil)
		want(t, err, code)
		if rd != nil {
			t.Error("unsafe preview")
		}
		_, err = r.SearchHit(device, target)
		want(t, err, code)
		want(t, r.Copy(device, Path("main", "file.txt"), target), code)
		want(t, r.WithRecycleTarget(device, target, func(*RecycleTarget) error { t.Fatal("unsafe recycle"); return nil }), code)
	}
	root := Path("main", "")
	entries, err := r.Browse(t.Context(), device, root)
	must(t, err)
	if len(entries) != 1 || entries[0].Name != "file.txt" {
		t.Fatalf("unsafe root listing %+v", entries)
	}
	results, err := r.Search(t.Context(), device, root, "outside")
	must(t, err)
	if len(results) != 0 {
		t.Error("search escaped")
	}
	want(t, r.Mkdir(device, Path("main", "junction/via")), ReparsePoint)
	if _, err := os.Stat(filepath.Join(outside, "via")); !os.IsNotExist(err) {
		t.Fatal("wrote through junction")
	}
}

// Turn an already registered, empty root into a junction without replacing
// its file ID. A cached root handle or a registration-time check alone fails.
func TestReparseAfterRegistration(t *testing.T) {
	r, dir := fixture(t)
	outside := t.TempDir()
	must(t, os.WriteFile(filepath.Join(outside, "outside"), []byte("outside"), 0600))
	template := filepath.Join(t.TempDir(), "junction")
	junction(t, template, outside)
	open := func(path string, access uint32) windows.Handle {
		ptr, err := windows.UTF16PtrFromString(path)
		must(t, err)
		h, err := windows.CreateFile(ptr, access, shareAll, nil, windows.OPEN_EXISTING,
			windows.FILE_FLAG_OPEN_REPARSE_POINT|windows.FILE_FLAG_BACKUP_SEMANTICS, 0)
		must(t, err)
		t.Cleanup(func() { windows.CloseHandle(h) })
		return h
	}
	templateHandle := open(template, windows.GENERIC_READ)
	var data [16384]byte
	var size, used uint32
	must(t, windows.DeviceIoControl(templateHandle, windows.FSCTL_GET_REPARSE_POINT, nil, 0, &data[0], uint32(len(data)), &size, nil))
	rootHandle := open(dir, windows.GENERIC_WRITE)
	must(t, windows.DeviceIoControl(rootHandle, windows.FSCTL_SET_REPARSE_POINT, &data[0], size, nil, 0, &used, nil))
	defer func() {
		clear(data[4:8])
		must(t, windows.DeviceIoControl(rootHandle, windows.FSCTL_DELETE_REPARSE_POINT, &data[0], 8, nil, 0, &used, nil))
	}()
	_, err := r.Stat(device, Path("main", "outside"))
	want(t, err, ReparsePoint)
	_, err = r.Browse(t.Context(), device, Path("main", ""))
	want(t, err, ReparsePoint)
	if len(r.Shares()) != 0 {
		t.Fatal("unsafe share remained visible")
	}
}

func TestAliasOverlapAndWholeDrive(t *testing.T) {
	r, dir := fixture(t)
	const folder = "Long Restricted Directory"
	sub := filepath.Join(dir, folder)
	must(t, os.Mkdir(sub, 0700))
	must(t, os.WriteFile(filepath.Join(sub, "movie.txt"), []byte("private"), 0600))
	ptr, _ := windows.UTF16PtrFromString(sub)
	var b [32768]uint16
	n, err := windows.GetShortPathName(ptr, &b[0], uint32(len(b)))
	must(t, err)
	if n == 0 || n >= uint32(len(b)) {
		t.Fatal("invalid short path")
	}
	alias := filepath.Base(windows.UTF16ToString(b[:n]))
	t.Logf("distinct 8.3 alias available=%t", alias != folder)
	must(t, r.Add("nested", sub, Permissions{Stat: true}))
	must(t, r.Add("drive", filepath.VolumeName(dir)+`\`, full))
	for _, rel := range []string{folder, alias, strings.ToLower(folder)} {
		item := Path("main", rel+"/movie.txt")
		entry, err := r.Stat(device, item)
		must(t, err)
		if entry.Name != "movie.txt" {
			t.Error("wrong canonical entry")
		}
		_, err = r.OpenVerifiedReader(t.Context(), device, ID(entry.FileID), Preview, nil)
		want(t, err, AccessDenied)
		want(t, r.Mkdir(device, Path("main", rel+"/new")), AccessDenied)
		dirEntry, err := r.Stat(device, Path("main", rel))
		must(t, err)
		if dirEntry.Name != folder {
			t.Error("alias not normalized")
		}
		for _, target := range []Target{Path("main", rel), ID(dirEntry.FileID)} {
			want(t, r.Rename(device, target, Path("main", "moved")), InvalidPath)
		}
	}
	rel := filepath.ToSlash(dir[3:]) + "/" + alias + "/movie.txt"
	_, err = r.OpenVerifiedReader(t.Context(), device, Path("drive", rel), Download, nil)
	want(t, err, AccessDenied)
	listed, err := r.Browse(t.Context(), device, Path("main", ""))
	must(t, err)
	if len(listed) != 0 {
		t.Fatal("restricted child disclosed")
	}
	results, err := r.Search(t.Context(), device, Path("main", ""), "movie")
	must(t, err)
	if len(results) != 0 {
		t.Fatal("restricted search result")
	}
}

func TestTokenAndShareRevocation(t *testing.T) {
	r, dir := fixture(t)
	must(t, os.Mkdir(filepath.Join(dir, "child"), 0700))
	sub := filepath.Join(dir, "child")
	must(t, os.WriteFile(filepath.Join(sub, "item"), []byte("bytes"), 0600))
	path := Path("main", "child/item")
	now := time.Now()
	r.now = func() time.Time { return now }
	entry, err := r.Stat(device, path)
	must(t, err)
	_, err = r.Stat("other", ID(entry.FileID))
	want(t, err, FileIDExpired)
	now = entry.ExpiresAt
	_, err = r.Stat(device, ID(entry.FileID))
	want(t, err, FileIDExpired)
	open := func(target Target) *VerifiedReader {
		rd, err := r.OpenVerifiedReader(t.Context(), device, target, Preview, nil)
		must(t, err)
		return rd
	}
	stopped := func(rd *VerifiedReader) {
		t.Helper()
		select {
		case <-rd.Done():
		default:
			t.Error("stream not cancelled")
		}
		_, err := rd.Read(make([]byte, 8))
		want(t, err, AccessDenied)
		if _, err := rd.target.Stat(); err == nil {
			t.Error("handle still live")
		}
	}
	rd := open(path)
	must(t, r.Add("child", sub, full))
	stopped(rd)
	entry, err = r.Stat(device, path)
	must(t, err)
	rd = open(ID(entry.FileID))
	direct := open(Path("child", "item"))
	must(t, r.Remove("child"))
	stopped(rd)
	stopped(direct)
	_, err = r.SearchHit(device, ID(entry.FileID))
	want(t, err, FileIDExpired)
	entry, err = r.Stat(device, path)
	must(t, err)
	rd = open(path)
	must(t, r.Remove("main"))
	stopped(rd)
	_, err = r.Stat(device, ID(entry.FileID))
	want(t, err, FileIDExpired)
	_, err = r.Browse(t.Context(), device, Path("main", ""))
	want(t, err, AccessDenied)
	_, err = r.Search(t.Context(), device, Path("main", ""), "item")
	want(t, err, AccessDenied)
	if len(r.Shares()) != 0 {
		t.Fatal("revoked shares listed")
	}
	must(t, r.Add("main", dir, full))
	_, err = r.Stat(device, ID(entry.FileID))
	want(t, err, FileIDExpired)
}

func TestPathReplacementAndVersion(t *testing.T) {
	r, dir := fixture(t)
	path := filepath.Join(dir, "file")
	must(t, os.WriteFile(path, []byte("original"), 0600))
	item := Path("main", "file")
	entry, err := r.Stat(device, item)
	must(t, err)
	unopened, err := r.Stat(device, item)
	must(t, err)
	reader, err := r.OpenVerifiedReader(t.Context(), device, ID(entry.FileID), Preview, &entry.Version)
	must(t, err)
	defer reader.Close()
	if err := os.Rename(path, path+".old"); err == nil {
		t.Fatal("live reader allowed path replacement")
	}
	raw, err := io.ReadAll(reader.target.File)
	must(t, err)
	if string(raw) != "original" {
		t.Fatal("handle followed replacement")
	}
	b := make([]byte, 8)
	must(t, reader.Close())
	must(t, os.Rename(path, path+".old"))
	must(t, os.WriteFile(path, []byte("replaced"), 0600))
	_, err = r.ReadRange(t.Context(), device, entry.FileID, entry.Version, 0, b)
	want(t, err, FileIDExpired)
	_, err = r.ReadRange(t.Context(), device, unopened.FileID, unopened.Version, 0, b)
	want(t, err, VersionMismatch)
	_, err = r.OpenVerifiedReader(t.Context(), device, item, Preview, &entry.Version)
	want(t, err, VersionMismatch)
	changed, err := r.Stat(device, item)
	must(t, err)
	if changed.Version.sameObject(entry.Version) {
		t.Fatal("missed identity change")
	}
	for _, off := range []int64{-1, math.MaxInt64} {
		_, err = r.ReadRange(t.Context(), device, changed.FileID, changed.Version, off, b)
		want(t, err, InvalidPath)
	}
	ctx, cancel := context.WithCancel(t.Context())
	active, err := r.OpenVerifiedReader(ctx, device, item, Preview, nil)
	must(t, err)
	cancel()
	_, err = active.Read(b)
	want(t, err, AccessDenied)
}

func TestWireVersionAndRejections(t *testing.T) {
	r, dir := fixture(t)
	must(t, os.WriteFile(filepath.Join(dir, "item.txt"), []byte("hello"), 0600))
	e, err := r.Stat(device, Path("main", "item.txt"))
	must(t, err)
	if !opaque.MatchString(e.FileID) || e.Version.FileID == e.FileID || len(e.Version.FileID) != 32 {
		t.Fatal("identity/capability confusion")
	}
	data, err := json.Marshal(e.Version)
	must(t, err)
	var fields map[string]string
	must(t, json.Unmarshal(data, &fields))
	if len(fields) != 4 || fields["volumeSerial"] == "" || fields["mtimeUnixNano"] == "" || fields["size"] != "5" || fields["fileId"] != e.Version.FileID {
		t.Fatal(string(data))
	}
	if got := Reject(&os.PathError{Path: dir, Err: os.ErrPermission}); got != (Rejection{"file_error", AccessDenied}) {
		t.Errorf("leaked error %v", got)
	}
}
