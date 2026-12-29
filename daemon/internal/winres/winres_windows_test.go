//go:build windows && amd64

package winres

import (
	"bytes"
	"debug/pe"
	"os"
	"os/exec"
	"path/filepath"
	"testing"
	"unsafe"

	"golang.org/x/sys/windows"
)

func check(t *testing.T, err error) {
	t.Helper()
	if err != nil {
		t.Fatal(err)
	}
}

func TestWindowsResources(t *testing.T) {
	ico, err := os.ReadFile("../desktop/pane.ico")
	check(t, err)
	generated, err := PaneIcon()
	check(t, err)
	if !bytes.Equal(ico, generated) {
		t.Fatal("regenerate pane.ico with pane-resgen -generate-icon")
	}
	meta := Metadata{"1.1.0", "Pane Desktop", "pane-desktop", "Pane.exe"}
	b, err := Generate(ico, meta)
	check(t, err)
	obj, err := pe.NewFile(bytes.NewReader(b))
	check(t, err)
	defer obj.Close()
	dir := obj.Section(".rsrc$01")
	if obj.Machine != pe.IMAGE_FILE_MACHINE_AMD64 || dir == nil || obj.Section(".rsrc$02") == nil || len(dir.Relocs) != 11 {
		t.Fatal("invalid COFF sections or relocation count")
	}
	for _, r := range dir.Relocs {
		if r.Type != 3 || r.VirtualAddress%4 != 0 || r.VirtualAddress+16 > dir.Size || obj.COFFSymbols[r.SymbolTableIndex].SectionNumber != 2 {
			t.Fatalf("invalid ADDR32NB relocation %+v", r)
		}
	}

	tmp := t.TempDir()
	for name, data := range map[string][]byte{
		"go.mod":                      []byte("module testapp\n\ngo 1.27.0\n"),
		"main.go":                     []byte("package main\nfunc main() {}\n"),
		"resource_windows_amd64.syso": b,
	} {
		check(t, os.WriteFile(filepath.Join(tmp, name), data, 0600))
	}
	exe := filepath.Join(tmp, "Pane.exe")
	cmd := exec.Command("go", "build", "-mod=readonly", "-o", exe, ".")
	cmd.Dir = tmp
	cmd.Env = append(os.Environ(), "GOWORK=off", "CGO_ENABLED=0")
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("build: %v %s", err, out)
	}

	h, err := windows.LoadLibraryEx(exe, 0, windows.LOAD_LIBRARY_AS_DATAFILE)
	check(t, err)
	defer windows.FreeLibrary(h)
	resource := func(id, typ windows.ResourceID) []byte {
		r, err := windows.FindResource(h, id, typ)
		check(t, err)
		data, err := windows.LoadResourceData(h, r)
		check(t, err)
		return data
	}
	if !bytes.Equal(resource(1, windows.RT_MANIFEST), manifest) {
		t.Fatal("manifest mismatch")
	}
	group := resource(1, windows.RT_GROUP_ICON)
	if len(group) != 6+8*14 || le.Uint16(group[4:]) != 8 {
		t.Fatal("group icon count")
	}
	for i := range 8 {
		e := ico[6+i*16:]
		start, n := le.Uint32(e[12:]), le.Uint32(e[8:])
		id := le.Uint16(group[6+i*14+12:])
		if int(id) != i+1 || !bytes.Equal(resource(windows.ResourceID(id), windows.RT_ICON), ico[start:start+n]) {
			t.Fatalf("icon %d", i)
		}
	}
	user := windows.NewLazySystemDLL("user32.dll")
	for _, size := range []uintptr{32, 256} {
		icon, _, err := user.NewProc("LoadImageW").Call(uintptr(h), 1, 1, size, size, 0)
		if icon == 0 {
			t.Fatalf("LoadImageW(%d): %v", size, err)
		}
		user.NewProc("DestroyIcon").Call(icon)
	}
	n, err := windows.GetFileVersionInfoSize(exe, nil)
	check(t, err)
	buf := make([]byte, n)
	ptr := unsafe.Pointer(&buf[0])
	check(t, windows.GetFileVersionInfo(exe, 0, n, ptr))
	for key, want := range map[string]string{
		"ProductName": "Pane", "ProductVersion": "1.1.0", "FileVersion": "1.1.0.0",
		"OriginalFilename": "Pane.exe", "CompanyName": "DogeOne", "FileDescription": "Pane Desktop",
		"InternalName": "pane-desktop", "LegalCopyright": "Copyright (c) DogeOne",
	} {
		var value *uint16
		var size uint32
		check(t, windows.VerQueryValue(ptr, "\\StringFileInfo\\040904B0\\"+key, unsafe.Pointer(&value), &size))
		if got := windows.UTF16PtrToString(value); got != want {
			t.Errorf("%s=%q, want %q", key, got, want)
		}
	}
}

func TestVersionNumbers(t *testing.T) {
	meta := Metadata{"2.3.4.5", "Pane", "pane", "Pane.exe"}
	b, err := versionInfo(meta)
	check(t, err)
	if le.Uint32(b[48:]) != 2<<16|3 || le.Uint32(b[52:]) != 4<<16|5 {
		t.Fatal("VS_FIXEDFILEINFO")
	}
	for _, v := range []string{"1", "1..2", "1.2.65536", "a.b.c", "1.2.3.4.5"} {
		meta.Version = v
		if _, err := versionInfo(meta); err == nil {
			t.Errorf("accepted %q", v)
		}
	}
}
