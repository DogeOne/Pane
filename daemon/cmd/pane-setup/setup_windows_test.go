package main

import (
	"archive/zip"
	"bytes"
	"context"
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"syscall"
	"testing"
	"time"
	"unsafe"

	"golang.org/x/sys/windows"
	"pane/daemon/internal/version"
)

func check(t *testing.T, err error) {
	t.Helper()
	if err != nil {
		t.Fatal(err)
	}
}

func payload(t *testing.T, body string, names ...string) []byte {
	t.Helper()
	if names == nil {
		names = payloadNames
	}
	var b bytes.Buffer
	z := zip.NewWriter(&b)
	for _, name := range names {
		w, err := z.Create(name)
		check(t, err)
		_, err = w.Write([]byte(body))
		check(t, err)
	}
	check(t, z.Close())
	return b.Bytes()
}

func writeOverlay(t *testing.T, dst, base string, data []byte) {
	t.Helper()
	src, err := os.Open(base)
	check(t, err)
	defer src.Close()
	out, err := os.Create(dst)
	check(t, err)
	defer out.Close()
	_, err = io.Copy(out, src)
	check(t, err)
	_, err = out.Write(data)
	check(t, err)
	check(t, out.Close())
}

// Use the test executable as a real PE for small install/upgrade fixtures.
// TestSetupOverlay separately builds and runs the actual setup command.
func installFixture(t *testing.T, s *setup, o options, data []byte) error {
	t.Helper()
	base, err := os.Executable()
	check(t, err)
	writeOverlay(t, s.self, base, data)
	return s.run(o, true)
}

func fileSize(t *testing.T, path string) int64 {
	t.Helper()
	info, err := os.Stat(path)
	check(t, err)
	return info.Size()
}

func expectTestPE(t *testing.T, path string) {
	t.Helper()
	base, err := os.Executable()
	check(t, err)
	if fileSize(t, base) != fileSize(t, path) {
		t.Fatal("uninstaller did not strip the ZIP")
	}
}

func fixture(t *testing.T) (*setup, options, *memoryRegistry, *int) {
	t.Helper()
	root := t.TempDir()
	dir := filepath.Join(root, "Pane 安装")
	count := 0
	reg := new(memoryRegistry)
	s := &setup{
		self: filepath.Join(root, "setup.exe"), reg: reg,
		searchPath: func() string { return "" },
		installFFmpeg: func(context.Context, string) error {
			t.Error("unexpected winget invocation")
			return nil
		},
		desktop: filepath.Join(root, "desktop"), programs: filepath.Join(root, "programs"), data: filepath.Join(root, "data"),
		stop: func(path string) error {
			if path != dir {
				return fmt.Errorf("unexpected stop directory %s", path)
			}
			count++
			return nil
		},
		cleanup: func(string) error { return errors.New("unexpected post-exit cleanup") },
	}
	for _, d := range []string{s.desktop, s.programs, s.data} {
		check(t, os.Mkdir(d, 0700))
	}
	check(t, os.WriteFile(filepath.Join(s.data, "pairing"), []byte("paired"), 0600))
	return s, options{dir: dir, desktop: true, menu: true}, reg, &count
}

func expect(t *testing.T, path, want string) {
	t.Helper()
	data, err := os.ReadFile(path)
	check(t, err)
	if string(data) != want {
		t.Fatalf("%s = %q", path, data)
	}
}
func absent(t *testing.T, path string) {
	t.Helper()
	if _, err := os.Stat(path); !os.IsNotExist(err) {
		t.Fatalf("expected %s absent: %v", path, err)
	}
}

func TestInstallUpgradeUninstall(t *testing.T) {
	s, o, reg, stops := fixture(t)
	check(t, installFixture(t, s, o, payload(t, "old")))
	for _, name := range payloadNames {
		expect(t, filepath.Join(o.dir, name), "old")
	}
	expectTestPE(t, filepath.Join(o.dir, uninstaller))
	absent(t, filepath.Join(o.dir, "ffmpeg"))
	app := filepath.Join(o.dir, "Pane.exe")
	remove := filepath.Join(o.dir, uninstaller)
	for k, v := range map[string]string{
		"DisplayName": "Pane", "DisplayVersion": version.Version, "Publisher": "DogeOne", "DisplayIcon": app + ",0",
		"InstallLocation": o.dir, "URLInfoAbout": "https://github.com/DogeOne/Pane", "UninstallString": `"` + remove + `" --uninstall`,
	} {
		if reg.values[k] != v {
			t.Errorf("%s=%s", k, reg.values[k])
		}
	}
	for _, k := range []string{"NoModify", "NoRepair"} {
		if reg.numbers[k] != 1 {
			t.Error(k)
		}
	}
	if reg.numbers["EstimatedSize"] != uint32((fileSize(t, remove)+int64(3*len(payloadNames))+1023)/1024) {
		t.Fatal("incorrect estimated size")
	}
	desktop := filepath.Join(s.desktop, "Pane.lnk")
	start := filepath.Join(s.programs, "Pane")
	check(t, inSTA(func() error {
		for name, target := range map[string]string{desktop: app, filepath.Join(start, "Pane.lnk"): app, filepath.Join(start, "Uninstall Pane.lnk"): remove} {
			link, err := readShortcut(name)
			if err != nil {
				return err
			}
			if !strings.EqualFold(link.target, target) || !strings.EqualFold(link.icon, target) || (target == remove) != (link.args == "--uninstall") {
				return fmt.Errorf("%s: %+v", name, link)
			}
			want := "DogeOne.Pane"
			if target == remove {
				want += ".Uninstall"
			}
			if err := checkLinkID(name, want); err != nil {
				return err
			}
		}
		return nil
	}))
	check(t, installFixture(t, s, o, payload(t, "new")))
	for _, name := range payloadNames {
		expect(t, filepath.Join(o.dir, name), "new")
	}
	expectTestPE(t, remove)
	reg.run = `"` + app + `" --minimized`
	check(t, s.uninstall(o))
	if *stops != 2 || reg.values != nil || reg.run != "" {
		t.Errorf("stops %d, registry %+v", *stops, reg)
	}
	absent(t, desktop)
	absent(t, start)
	absent(t, o.dir)
	expect(t, filepath.Join(s.data, "pairing"), "paired")
}

func checkLinkID(path, want string) error {
	var store *object
	hr, _, _ := windows.NewLazySystemDLL("shell32.dll").NewProc("SHGetPropertyStoreFromParsingName").Call(
		uintptr(unsafe.Pointer(wide(path))), 0, 0, uintptr(unsafe.Pointer(&iidStore)), uintptr(unsafe.Pointer(&store)))
	if err := hresult(hr); err != nil {
		return err
	}
	defer store.release()
	var value stringVariant
	if err := store.call(5, uintptr(unsafe.Pointer(&appIDKey)), uintptr(unsafe.Pointer(&value))); err != nil {
		return err
	}
	defer ole.NewProc("PropVariantClear").Call(uintptr(unsafe.Pointer(&value)))
	if value.vt != 31 || windows.UTF16PtrToString(value.str) != want {
		return fmt.Errorf("missing AppUserModelID on %s", path)
	}
	return nil
}

func TestUninstallScopesLinksRunAndData(t *testing.T) {
	s, o, reg, _ := fixture(t)
	check(t, installFixture(t, s, o, payload(t, "first")))
	outside := o.dir + " second"
	check(t, os.Mkdir(outside, 0700))
	other := filepath.Join(outside, "Pane.exe")
	check(t, os.WriteFile(other, []byte("other"), 0600))
	link := filepath.Join(s.desktop, "Pane.lnk")
	check(t, inSTA(func() error { return (shortcut{target: other, icon: other}).save(link) }))
	reg.run = `"` + other + `" --minimized`
	extra := filepath.Join(o.dir, "unrelated.txt")
	check(t, os.WriteFile(extra, []byte("keep"), 0600))
	o.removeData = true
	check(t, s.uninstall(o))
	absent(t, s.data)
	absent(t, filepath.Join(o.dir, "Pane.exe"))
	expect(t, other, "other")
	expect(t, extra, "keep")
	if reg.run != `"`+other+`" --minimized` {
		t.Fatal("removed outside startup value")
	}
	check(t, inSTA(func() error {
		got, err := readShortcut(link)
		if err == nil && !strings.EqualFold(got.target, other) {
			return fmt.Errorf("changed outside link: %s", got.target)
		}
		return err
	}))
}

func TestNestedDesktopIsNotOwned(t *testing.T) {
	s, o, reg, _ := fixture(t)
	check(t, installFixture(t, s, o, payload(t, "installed")))
	app := filepath.Join(o.dir, "Pane.exe")
	sub := filepath.Join(o.dir, "sub")
	check(t, os.Mkdir(sub, 0700))
	portable := filepath.Join(sub, "Pane.exe")
	check(t, os.WriteFile(portable, []byte("portable"), 0600))
	if !directChild(strings.ToUpper(o.dir), app) || directChild(o.dir, portable) {
		t.Fatal("ownership must be case-insensitive and limited to direct children")
	}
	// Exercise the exact stopOne decision on synthetic process image paths.
	var stopped []string
	s.stop = func(dir string) error {
		for _, image := range []string{app, portable, filepath.Join(sub, "pane-desktop.exe")} {
			if installedDesktop(dir, image) {
				stopped = append(stopped, image)
			}
		}
		return nil
	}
	link := filepath.Join(s.desktop, "Pane.lnk")
	check(t, inSTA(func() error { return (shortcut{target: portable, icon: portable}).save(link) }))
	command := `"` + portable + `" --minimized`
	reg.run = command
	check(t, s.uninstall(o))
	if !slices.Equal(stopped, []string{app}) || reg.run != command || reg.values != nil {
		t.Fatalf("stopped %v, registry %+v", stopped, reg)
	}
	absent(t, app)
	absent(t, filepath.Join(s.programs, "Pane"))
	expect(t, portable, "portable")
	check(t, inSTA(func() error {
		got, err := readShortcut(link)
		if err == nil && !strings.EqualFold(got.target, portable) {
			return fmt.Errorf("changed nested shortcut target to %q", got.target)
		}
		return err
	}))
}

func TestUnregisterBeforeDataRemoval(t *testing.T) {
	s, o, reg, _ := fixture(t)
	o.desktop, o.menu, o.removeData = false, false, true
	check(t, installFixture(t, s, o, payload(t, "installed")))
	reg.run = `"` + filepath.Join(o.dir, "Pane.exe") + `" --minimized`
	locked, err := os.Open(filepath.Join(s.data, "pairing"))
	check(t, err)
	defer locked.Close()
	if err = s.uninstall(o); err == nil {
		t.Fatal("expected locked data file removal to fail")
	}
	if reg.run != "" || reg.values != nil {
		t.Fatalf("data cleanup failure left registry entries: %+v", reg)
	}
	expect(t, locked.Name(), "paired")
}

func TestInstalledUninstallerInfersModeAndDelegatesLastFile(t *testing.T) {
	s, o, _, _ := fixture(t)
	o.desktop, o.menu = false, false
	check(t, installFixture(t, s, o, payload(t, "one")))
	s.self = filepath.Join(o.dir, uninstaller)
	called := false
	s.cleanup = func(dir string) error { called = dir == o.dir; return nil }
	var diag bytes.Buffer
	code := runAs(s.self, []string{"--silent", "--remove-data"}, &bytes.Buffer{}, &diag,
		func(self string, parsed options, silent bool) error {
			if self != s.self || !silent || !parsed.uninstall || !parsed.removeData || parsed.dir != o.dir {
				t.Fatalf("unexpected options: %+v", parsed)
			}
			return s.run(parsed, silent)
		})
	if code != 0 || diag.Len() != 0 {
		t.Fatalf("uninstaller returned %d: %s", code, &diag)
	}
	if !called {
		t.Fatal("expected deferred cleanup")
	}
	expectTestPE(t, s.self)
	absent(t, filepath.Join(o.dir, "Pane.exe"))
	absent(t, s.data)
}

func TestProtectedInstallDirectories(t *testing.T) {
	// Only validate names and file identities here. All writes use fixture paths.
	known := func(id *windows.KNOWNFOLDERID) string {
		t.Helper()
		path, err := windows.KnownFolderPath(id, windows.KF_FLAG_DONT_VERIFY)
		check(t, err)
		return path
	}
	local, roaming := known(windows.FOLDERID_LocalAppData), known(windows.FOLDERID_RoamingAppData)
	for _, dir := range []string{
		known(windows.FOLDERID_Profile), local, filepath.Join(local, "Programs"), roaming,
		known(windows.FOLDERID_Desktop), known(windows.FOLDERID_Documents), known(windows.FOLDERID_Downloads),
		known(windows.FOLDERID_StartMenu), known(windows.FOLDERID_Programs),
		known(windows.FOLDERID_ProgramFiles), known(windows.FOLDERID_ProgramFilesX86), known(windows.FOLDERID_ProgramData),
		os.Getenv("SystemDrive") + `\Users`, filepath.Join(roaming, "Pane"), filepath.Join(roaming, "Pane", "sub"),
	} {
		if err := validateDir(strings.ToUpper(dir) + `\`); !errors.Is(err, errDir) {
			t.Errorf("expected protected directory %q, got %v", dir, err)
		}
	}
	check(t, validateDir(filepath.Join(local, "Programs", "Pane")))
	check(t, validateDir(filepath.Join(t.TempDir(), "Pane")))

	s, o, reg, stops := fixture(t)
	for _, dir := range []string{s.data, filepath.Join(s.data, "sub")} {
		o.dir = dir
		if err := installFixture(t, s, o, payload(t, "bad")); !errors.Is(err, errDir) {
			t.Fatalf("accepted injected data path %q: %v", dir, err)
		}
	}
	if reg.values != nil || *stops != 0 {
		t.Fatal("rejected data path caused side effects")
	}
	absent(t, filepath.Join(s.data, "sub"))
	expect(t, filepath.Join(s.data, "pairing"), "paired")

	// Environment paths can differ from the shell's redirected known folders.
	t.Setenv("USERPROFILE", t.TempDir())
	t.Setenv("LOCALAPPDATA", t.TempDir())
	t.Setenv("APPDATA", t.TempDir())
	for _, dir := range []string{
		os.Getenv("USERPROFILE"), os.Getenv("LOCALAPPDATA"), filepath.Join(os.Getenv("LOCALAPPDATA"), "Programs"),
		os.Getenv("APPDATA"), filepath.Join(os.Getenv("APPDATA"), "Pane", "new"),
	} {
		if err := validateDir(dir); !errors.Is(err, errDir) {
			t.Errorf("unprotected environment path %q: %v", dir, err)
		}
	}
	check(t, validateDir(filepath.Join(os.Getenv("LOCALAPPDATA"), "Programs", "Pane")))
}

func TestRejectedBeforeStop(t *testing.T) {
	s, o, reg, stops := fixture(t)
	win, err := windows.GetWindowsDirectory()
	check(t, err)
	for _, dir := range []string{"", ".", "..", `C:\`, `C:relative`, `folder\Pane`, `C:\one\..\Pane`, `\\?\C:\Windows`, win, filepath.Join(win, "System32"), o.dir + ":ads", o.dir + "."} {
		if validateDir(dir) == nil {
			t.Errorf("accepted %q", dir)
		}
	}
	for _, name := range []string{"..", "../Pane.exe", `..\Pane.exe`, `C:\Pane.exe`, "/Pane.exe", "sub/Pane.exe", "Pane.exe:evil", "Pane.exe", "pane.exe", "extra.txt"} {
		if installFixture(t, s, o, payload(t, "bad", append(slices.Clone(payloadNames), name)...)) == nil {
			t.Errorf("accepted %q", name)
		}
	}
	if installFixture(t, s, o, payload(t, "bad", "Pane.exe")) == nil || installFixture(t, s, o, nil) == nil {
		t.Fatal("incomplete install")
	}
	if s.uninstall(o) == nil {
		t.Fatal("unregistered uninstall")
	}
	if *stops != 0 || reg.values != nil {
		t.Fatal("rejection had side effects")
	}
	absent(t, o.dir)
	for _, target := range []string{o.dir, o.dir + "2\\Pane.exe", filepath.Dir(o.dir), "Pane.exe"} {
		if inside(o.dir, target) {
			t.Errorf("outside target %s", target)
		}
	}
}

func TestFailedUpgradeKeepsOldFiles(t *testing.T) {
	s, o, _, _ := fixture(t)
	o.desktop, o.menu = false, false
	check(t, installFixture(t, s, o, payload(t, "first")))
	f, err := os.Open(filepath.Join(o.dir, "panectl.exe"))
	check(t, err)
	defer f.Close()
	if err = installFixture(t, s, o, payload(t, "replacement")); err == nil {
		t.Fatal("expected locked file error")
	}
	for _, name := range payloadNames {
		expect(t, filepath.Join(o.dir, name), "first")
	}
}

func TestFirstInstallDoesNotReplaceUnrelatedFiles(t *testing.T) {
	s, o, reg, stops := fixture(t)
	check(t, os.Mkdir(o.dir, 0700))
	path := filepath.Join(o.dir, "README.md")
	check(t, os.WriteFile(path, []byte("keep"), 0600))
	if err := installFixture(t, s, o, payload(t, "new")); !errors.Is(err, errDir) {
		t.Fatal(err)
	}
	expect(t, path, "keep")
	if *stops != 0 || reg.values != nil {
		t.Fatal("changed unrelated installation")
	}
}

func TestLegacyReadmeMigration(t *testing.T) {
	s, o, _, _ := fixture(t)
	o.desktop, o.menu = false, false
	legacy := filepath.Join(o.dir, legacyReadme)
	nested := filepath.Join(o.dir, "personal", legacyReadme)
	check(t, os.MkdirAll(filepath.Dir(nested), 0700))
	check(t, os.WriteFile(nested, []byte("keep"), 0600))
	check(t, os.WriteFile(legacy, []byte("old Chinese guide"), 0600))
	check(t, installFixture(t, s, o, payload(t, "first")))
	expect(t, legacy, "old Chinese guide") // No legacy cleanup on a first install.
	if validatePayload(zipFiles(t, append(slices.Clone(payloadNames), legacyReadme)...)) == nil {
		t.Fatal("accepted the retired README name in a new payload")
	}
	// Recreate the old installation layout without an English suffix.
	english := filepath.Join(o.dir, "README_EN.md")
	check(t, os.Remove(english))
	check(t, installFixture(t, s, o, payload(t, "upgrade")))
	expect(t, filepath.Join(o.dir, "README.md"), "upgrade")
	expect(t, english, "upgrade")
	absent(t, legacy)
	expect(t, nested, "keep")

	check(t, os.WriteFile(legacy, []byte("legacy"), 0600))
	check(t, s.uninstall(o))
	absent(t, legacy)
	absent(t, english)
	expect(t, nested, "keep")
}

func TestLegacyReadmeRollback(t *testing.T) {
	dir, stage := t.TempDir(), t.TempDir()
	legacy := filepath.Join(dir, legacyReadme)
	check(t, os.WriteFile(legacy, []byte("original"), 0600))
	check(t, os.WriteFile(filepath.Join(stage, "README_EN.md"), []byte("new"), 0600))
	failure := errors.New("registration failed")
	err := replaceFiles(dir, stage, []string{"README_EN.md"}, true, false, nil, func() error {
		absent(t, legacy)
		return failure
	})
	if !errors.Is(err, failure) {
		t.Fatalf("expected registration failure, got %v", err)
	}
	expect(t, legacy, "original")
	absent(t, filepath.Join(dir, "README_EN.md"))
}

func TestLegacyReadmeSkipsNonRegularEntries(t *testing.T) {
	for _, kind := range []string{"directory", "symlink"} {
		t.Run(kind, func(t *testing.T) {
			s, o, _, _ := fixture(t)
			o.desktop, o.menu = false, false
			check(t, installFixture(t, s, o, payload(t, "first")))
			legacy := filepath.Join(o.dir, legacyReadme)
			if kind == "directory" {
				check(t, os.Mkdir(legacy, 0700))
			} else {
				target := filepath.Join(t.TempDir(), "external")
				check(t, os.WriteFile(target, []byte("keep"), 0600))
				if err := os.Symlink(target, legacy); err != nil {
					t.Skipf("creating symlinks requires Windows developer mode or privilege: %v", err)
				}
			}
			check(t, installFixture(t, s, o, payload(t, "upgrade")))
			check(t, s.uninstall(o))
			if kind == "directory" {
				info, err := os.Stat(legacy)
				check(t, err)
				if !info.IsDir() {
					t.Fatal("legacy directory was replaced")
				}
			} else {
				expect(t, legacy, "keep")
			}
		})
	}
}

func TestNativeDialogDefaults(t *testing.T) {
	for _, mode := range []string{"slim", "no-winget", "full", "present", "local", "uninstall"} {
		t.Run(mode, func(t *testing.T) {
			s, o, _, _ := fixture(t)
			o.launch = true
			o.uninstall = mode == "uninstall"
			path := t.TempDir()
			s.searchPath = func() string { return path }
			if mode != "no-winget" {
				check(t, os.WriteFile(filepath.Join(path, "winget.exe"), []byte("winget"), 0600))
			}
			if mode == "present" {
				writeTools(t, path)
			}
			if mode == "local" {
				writeTools(t, filepath.Join(o.dir, "ffmpeg", "bin"))
			}
			names := payloadNames
			if mode == "full" {
				names = slices.Concat(names, ffmpegNames)
			}
			s.payload = &setupPayload{files: zipFiles(t, names...)}
			check(t, inSTA(func() error {
				// A hidden native parent exercises the controls, icon and DPI
				// changes without an interactive window or a live setup command.
				d := dialog{s: s, o: o}
				d.instance, _, _ = kernel32.NewProc("GetModuleHandleW").Call(0)
				h, _, err := createWindow.Call(0, uintptr(unsafe.Pointer(wide("STATIC"))), 0, style, 0, 0, 0, 0, 0, 0, d.instance, 0)
				if h == 0 {
					return err
				}
				d.hwnd = h
				defer d.freeGraphics()
				defer user32.NewProc("DestroyWindow").Call(h)
				if err := d.controlsForMode(); err != nil {
					return err
				}
				// GWL_STYLE: SS_ICON | SS_REALSIZECONTROL, without SS_NOTIFY.
				logoStyle, _, _ := user32.NewProc("GetWindowLongW").Call(d.handle(idLogo), ^uintptr(15))
				if logoStyle&0x15f != 0x43 {
					return fmt.Errorf("unexpected logo style %#x", logoStyle)
				}
				for _, dpi := range []uintptr{96, 120, 144, 192} {
					d.layout(dpi, 0)
					if d.logo == 0 || d.font == 0 || d.heading == 0 {
						return fmt.Errorf("missing setup graphics at %d DPI", dpi)
					}
				}
				want := map[int]uintptr{idDesktop: 1, idMenu: 1, idLaunch: 1}
				if o.uninstall {
					want = map[int]uintptr{idData: 0}
				}
				show := mode == "slim" || mode == "no-winget"
				if d.showFFmpeg != show || (d.height > 364) != show {
					return fmt.Errorf("unexpected FFmpeg checkbox or height %d", d.height)
				}
				if h := d.handle(idFFmpeg); h != 0 {
					flags, _, _ := user32.NewProc("GetWindowLongW").Call(h, ^uintptr(15))
					if (flags&0x10000000 != 0) != show {
						return fmt.Errorf("unexpected checkbox visibility %#x", flags)
					}
				}
				if show {
					enabled, _, _ := user32.NewProc("IsWindowEnabled").Call(d.handle(idFFmpeg))
					if (enabled != 0) != (mode == "slim") {
						return fmt.Errorf("FFmpeg enabled = %d", enabled)
					}
					want[idFFmpeg] = enabled
				}
				text := d.completionText()
				if strings.Contains(text, "winget install Gyan.FFmpeg") != show ||
					show && (!strings.Contains(text, filepath.Join(o.dir, "ffmpeg", "bin")) || !strings.Contains(text, localized("offline Full", "离线完整版"))) {
					return fmt.Errorf("unexpected completion text %s", text)
				}
				for id, value := range want {
					actual, _, _ := send.Call(d.handle(id), 0xf0, 0, 0)
					if d.handle(id) == 0 || actual != value {
						return fmt.Errorf("checkbox %d = %d", id, actual)
					}
				}
				if mode == "local" {
					d.updateFFmpegOption(path)
					if !d.showFFmpeg || d.height <= 364 {
						return errors.New("did not offer winget for empty folder")
					}
					send.Call(d.handle(idFFmpeg), 0xf1, 0, 0)
					d.updateFFmpegOption(o.dir)
					if d.showFFmpeg || d.height != 364 {
						return errors.New("did not hide winget for existing bundle")
					}
					d.updateFFmpegOption(path)
					if checked, _, _ := send.Call(d.handle(idFFmpeg), 0xf0, 0, 0); checked != 0 {
						return errors.New("lost opt-out after folder change")
					}
				}
				return nil
			}))
		})
	}
}

func writeTools(t *testing.T, dir string) {
	t.Helper()
	check(t, os.MkdirAll(dir, 0700))
	for _, name := range []string{"ffmpeg.exe", "ffprobe.exe"} {
		check(t, os.WriteFile(filepath.Join(dir, name), []byte("local"), 0600))
	}
}

func zipFiles(t *testing.T, names ...string) []*zip.File {
	t.Helper()
	data := payload(t, "entry", names...)
	r, err := zip.NewReader(bytes.NewReader(data), int64(len(data)))
	check(t, err)
	return r.File
}

func TestFFmpegAdvisory(t *testing.T) {
	for _, where := range []string{"", "ffmpeg/bin", "path"} {
		base := t.TempDir()
		dir := filepath.Join(base, where)
		path := filepath.Join(base, "gone") + ";" + filepath.Join(base, "path")
		check(t, os.MkdirAll(dir, 0700))
		check(t, os.WriteFile(filepath.Join(dir, "ffmpeg.exe"), nil, 0600))
		if hasFFmpeg(base, path) {
			t.Fatal("missing ffprobe")
		}
		check(t, os.WriteFile(filepath.Join(dir, "ffprobe.exe"), nil, 0600))
		if !hasFFmpeg(base, path) {
			t.Errorf("missing tools at %q", dir)
		}
	}
}

func TestPayloadAllowlist(t *testing.T) {
	for _, group := range [][]string{nil, ffmpegNames[:2], ffmpegNames} {
		files := zipFiles(t, slices.Concat(payloadNames, group)...)
		check(t, validatePayload(files))
		if hasBundledFFmpeg(files) != (len(group) > 0) {
			t.Fatalf("incorrect bundle detection for %v", group)
		}
	}
	for _, group := range [][]string{
		{ffmpegExe}, {ffprobeExe}, {ffmpegLicense}, {ffmpegExe, ffmpegLicense},
		{ffprobeExe, ffmpegLicense}, {ffmpegExe, ffprobeExe, ffprobeExe},
		{ffmpegExe, ffprobeExe, "ffmpeg/bin/extra.exe"}, {"ffmpeg/bin/../ffmpeg.exe"},
		{"ffmpeg/bin/ffmpeg.exe:ads"}, {"ffmpeg/bin/FFMPEG.exe"}, {"ffmpeg\\bin\\ffmpeg.exe"},
	} {
		if validatePayload(zipFiles(t, slices.Concat(payloadNames, group)...)) == nil {
			t.Errorf("accepted %v", group)
		}
	}
	files := zipFiles(t, slices.Concat(payloadNames, ffmpegNames)...)
	last := files[len(files)-1]
	for _, size := range []uint64{0, 512<<20 + 1} {
		last.UncompressedSize64 = size
		if validatePayload(files) == nil {
			t.Errorf("accepted size %d", size)
		}
	}
	last.UncompressedSize64 = 512 << 20
	check(t, validatePayload(files))
	last.SetMode(os.ModeSymlink | 0777)
	if validatePayload(files) == nil {
		t.Fatal("accepted symlink")
	}
}

func TestFFmpegUpgradeAndRollback(t *testing.T) {
	s, o, reg, stops := fixture(t)
	o.desktop, o.menu = false, false
	names := slices.Concat(payloadNames, ffmpegNames)
	full := payload(t, "bundled", names...)
	user := filepath.Join(o.dir, ffmpegExe)
	check(t, os.MkdirAll(filepath.Dir(user), 0700))
	check(t, os.WriteFile(user, []byte("user"), 0600))
	if err := installFixture(t, s, o, full); !errors.Is(err, errDir) || reg.values != nil || *stops != 0 {
		t.Fatalf("first install overwrote an existing file: %v", err)
	}
	check(t, installFixture(t, s, o, payload(t, "slim")))
	check(t, installFixture(t, s, o, payload(t, "upgrade")))
	expect(t, user, "user")
	absent(t, filepath.Join(o.dir, ffprobeExe))
	if err := installFixture(t, s, o, full); !errors.Is(err, errBundleConflict) || !errors.Is(err, errDir) {
		t.Fatalf("expected user tool conflict, got %v", err)
	}
	expect(t, user, "user")
	check(t, os.Remove(user))
	check(t, installFixture(t, s, o, full))
	locked, err := os.Open(filepath.Join(o.dir, ffmpegLicense))
	check(t, err)
	defer locked.Close()
	if err := installFixture(t, s, o, payload(t, "next", names...)); err == nil {
		t.Fatal("expected locked license to roll back all files")
	}
	check(t, locked.Close())
	for _, name := range names {
		expect(t, filepath.Join(o.dir, name), "bundled")
	}
	extra := filepath.Join(filepath.Dir(user), "unrelated")
	check(t, os.WriteFile(extra, []byte("keep"), 0600))
	check(t, s.uninstall(o))
	expect(t, extra, "keep")
	for _, name := range names {
		absent(t, filepath.Join(o.dir, name))
	}
}

func TestSlimPreservesUserTools(t *testing.T) {
	s, o, _, _ := fixture(t)
	check(t, installFixture(t, s, o, payload(t, "slim")))
	check(t, os.MkdirAll(filepath.Join(o.dir, "ffmpeg/bin"), 0700))
	external := filepath.Join(t.TempDir(), "tool")
	check(t, os.WriteFile(external, []byte("user"), 0600))
	check(t, os.Link(external, filepath.Join(o.dir, ffmpegExe)))
	for _, name := range []string{ffprobeExe, ffmpegLicense} {
		check(t, os.WriteFile(filepath.Join(o.dir, name), []byte("user"), 0600))
	}
	check(t, s.uninstall(o))
	for _, name := range ffmpegNames {
		expect(t, filepath.Join(o.dir, name), "user")
	}
	sameFile(t, external, filepath.Join(o.dir, ffmpegExe))
	absent(t, filepath.Join(o.dir, manifestName))
}

func sameFile(t *testing.T, a, b string) {
	t.Helper()
	first, err := os.Stat(a)
	check(t, err)
	second, err := os.Stat(b)
	check(t, err)
	if !os.SameFile(first, second) {
		t.Fatalf("%s and %s no longer linked", a, b)
	}
}

func TestFullOwnership(t *testing.T) {
	for _, mode := range []string{"clean", "slim", "modified", "linked", "replaced", "legacy"} {
		t.Run(mode, func(t *testing.T) {
			s, o, _, _ := fixture(t)
			o.desktop, o.menu = false, false
			full := payload(t, "full", slices.Concat(payloadNames, ffmpegNames)...)
			check(t, installFixture(t, s, o, full))
			m := readManifest(o.dir)
			if len(m) != len(payloadNames)+len(ffmpegNames)+1 {
				t.Fatalf("missing ownership records: %+v", m)
			}
			path := filepath.Join(o.dir, ffmpegExe)
			ext := filepath.Join(t.TempDir(), "external")
			want := "full"
			switch mode {
			case "clean":
				check(t, installFixture(t, s, o, full))
			case "slim":
				check(t, installFixture(t, s, o, payload(t, "slim")))
			case "linked":
				check(t, os.Link(path, ext))
			case "modified":
				want = "edit"
				check(t, os.WriteFile(path, []byte(want), 0600))
			case "replaced":
				check(t, os.Rename(path, ext))
				check(t, os.WriteFile(path, []byte(want), 0600))
			case "legacy":
				check(t, os.Remove(filepath.Join(o.dir, manifestName)))
			}
			clean := mode == "clean" || mode == "slim"
			if !clean && installFixture(t, s, o, full) == nil {
				t.Fatal("accepted conflicting FFmpeg")
			}
			check(t, s.uninstall(o))
			if clean {
				absent(t, filepath.Join(o.dir, "ffmpeg/bin"))
				absent(t, filepath.Join(o.dir, "ffmpeg"))
				absent(t, o.dir)
			} else {
				expect(t, path, want)
				if mode == "linked" {
					sameFile(t, path, ext)
				}
			}
		})
	}
}

func TestTargetChangesDuringStop(t *testing.T) {
	for _, mode := range []string{"user tool", "hard link", "directory"} {
		t.Run(mode, func(t *testing.T) {
			s, o, _, _ := fixture(t)
			o.desktop, o.menu = false, false
			names := slices.Concat(payloadNames, ffmpegNames)
			check(t, installFixture(t, s, o, payload(t, "old", names...)))
			tool := filepath.Join(o.dir, ffprobeExe)
			external := filepath.Join(t.TempDir(), "tool")
			readme := filepath.Join(o.dir, "README.md")
			s.stop = func(string) error {
				switch mode {
				case "hard link":
					return os.Link(tool, external)
				case "user tool":
					return os.WriteFile(tool, []byte("user"), 0600)
				default:
					check(t, os.Rename(readme, readme+".previous"))
					check(t, os.Mkdir(readme, 0700))
					return os.WriteFile(filepath.Join(readme, "personal"), []byte("user"), 0600)
				}
			}
			if err := installFixture(t, s, o, payload(t, "new", names...)); !errors.Is(err, errDir) {
				t.Fatalf("expected conflict: %v", err)
			}
			expect(t, filepath.Join(o.dir, "Pane.exe"), "old")
			switch mode {
			case "hard link":
				sameFile(t, tool, external)
			case "user tool":
				expect(t, tool, "user")
			case "directory":
				expect(t, filepath.Join(readme, "personal"), "user")
			}
		})
	}
}

func TestLiveInstallBlocksRelocation(t *testing.T) {
	s, o, reg, stops := fixture(t)
	check(t, installFixture(t, s, o, payload(t, "old")))
	reg.values["sentinel"] = "untouched"
	first := o.dir
	o.dir += " B"
	if err := installFixture(t, s, o, payload(t, "new")); err == nil || !strings.Contains(err.Error(), "Uninstall") || !strings.Contains(err.Error(), "卸载") {
		t.Fatalf("unexpected relocation result: %v", err)
	}
	absent(t, o.dir)
	expect(t, filepath.Join(first, "Pane.exe"), "old")
	if *stops != 0 || reg.values["sentinel"] != "untouched" || reg.values["InstallLocation"] != first {
		t.Fatal("relocation changed registered install")
	}
}

func TestRenameBackupAndRollback(t *testing.T) {
	for _, locked := range []bool{false, true} {
		dir, stage := t.TempDir(), t.TempDir()
		path, ext := filepath.Join(dir, "Pane.exe"), filepath.Join(dir, "external")
		check(t, os.WriteFile(path, []byte("old"), 0600))
		check(t, os.Link(path, ext))
		check(t, os.WriteFile(filepath.Join(stage, "Pane.exe"), []byte("new"), 0600))
		backup := filepath.Join(stage, "Pane.exe.old")
		var lock *os.File
		failure := errors.New("registry unavailable")
		err := replaceFiles(dir, stage, []string{"Pane.exe"}, true, false, nil, func() error {
			sameFile(t, backup, ext)
			expect(t, path, "new")
			if locked {
				var e error
				lock, e = os.Open(path)
				check(t, e)
			}
			return failure
		})
		if !errors.Is(err, failure) || errors.Is(err, errRecovery) != locked {
			t.Fatalf("rollback: %v", err)
		}
		if locked {
			check(t, lock.Close())
			sameFile(t, backup, ext)
		} else {
			sameFile(t, path, ext)
			absent(t, backup)
		}
	}
}

func TestFFmpegReparseParent(t *testing.T) {
	s, o, _, stops := fixture(t)
	check(t, installFixture(t, s, o, payload(t, "slim")))
	outside := t.TempDir()
	if err := os.Symlink(outside, filepath.Join(o.dir, "ffmpeg")); err != nil {
		t.Skipf("creating symlinks requires Windows developer mode or privilege: %v", err)
	}
	if err := installFixture(t, s, o, payload(t, "full", slices.Concat(payloadNames, ffmpegNames)...)); !errors.Is(err, errDir) || *stops != 0 {
		t.Fatalf("accepted reparse parent: %v", err)
	}
	absent(t, filepath.Join(outside, "bin"))
	writeTools(t, filepath.Join(outside, "bin"))
	check(t, s.uninstall(o))
	expect(t, filepath.Join(outside, "bin", "ffmpeg.exe"), "local")
}

func TestInterruptedFullUpgradeRemovesOnlyNewDirectories(t *testing.T) {
	s, o, _, _ := fixture(t)
	o.desktop, o.menu = false, false
	check(t, installFixture(t, s, o, payload(t, "slim")))
	media := filepath.Join(o.dir, "ffmpeg")
	check(t, os.Mkdir(media, 0700))
	s.stop = func(string) error { return errors.New("interrupted") }
	if err := installFixture(t, s, o, payload(t, "full", slices.Concat(payloadNames, ffmpegNames)...)); err == nil {
		t.Fatal("expected upgrade to fail")
	}
	expect(t, filepath.Join(o.dir, "Pane.exe"), "slim")
	absent(t, filepath.Join(media, "bin"))
	_, err := os.Stat(media)
	check(t, err)
}

func TestAppExecLinkData(t *testing.T) {
	const reparse = windows.FILE_ATTRIBUTE_REPARSE_POINT
	for _, test := range []struct {
		attrs, tag uint32
		want       bool
	}{
		{reparse | windows.FILE_ATTRIBUTE_ARCHIVE, 0x8000001B, true},
		{reparse | windows.FILE_ATTRIBUTE_DIRECTORY, 0x8000001B, false},
		{windows.FILE_ATTRIBUTE_ARCHIVE, 0x8000001B, false},
		{reparse, windows.IO_REPARSE_TAG_SYMLINK, false},
		{reparse, windows.IO_REPARSE_TAG_MOUNT_POINT, false},
		{reparse, 0, false},
	} {
		data := windows.Win32finddata{FileAttributes: test.attrs, Reserved0: test.tag}
		if appExecLinkData(&data) != test.want {
			t.Errorf("unexpected alias detection for attributes %#x, tag %#x", test.attrs, test.tag)
		}
	}
}

func TestWindowsAppsWinget(t *testing.T) {
	local := os.Getenv("LOCALAPPDATA")
	if !filepath.IsAbs(local) {
		t.Skip("LOCALAPPDATA unavailable")
	}
	dir := filepath.Join(local, "Microsoft", "WindowsApps")
	exe := filepath.Join(dir, "winget.exe")
	// Inspect the host entry without opening its target or running winget.
	var data windows.Win32finddata
	h, err := windows.FindFirstFile(wide(exe), &data)
	if os.IsNotExist(err) {
		t.Skip("no WindowsApps winget on this host")
	}
	check(t, err)
	check(t, windows.FindClose(h))
	if data.Reserved0 == 0x8000001B && !isAppExecLink(exe) {
		t.Fatal("failed to detect the WindowsApps execution alias")
	}
	if got := findWinget(dir); got != exe {
		t.Fatalf("WindowsApps winget not found for tag %#x: %q", data.Reserved0, got)
	}
	t.Logf("found winget without launching it, reparse tag %#x", data.Reserved0)
}

func TestDanglingToolLinks(t *testing.T) {
	dir, valid := t.TempDir(), t.TempDir()
	check(t, os.WriteFile(filepath.Join(dir, "ffprobe.exe"), []byte("probe"), 0600))
	for _, name := range []string{"winget.exe", "ffmpeg.exe"} {
		if err := os.Symlink(filepath.Join(dir, "missing"), filepath.Join(dir, name)); err != nil {
			t.Skipf("creating symlinks requires Windows developer mode or privilege: %v", err)
		}
	}
	if hasFFmpeg(dir, dir) || isAppExecLink(filepath.Join(dir, "winget.exe")) || findWinget(dir) != "" {
		t.Fatal("accepted dangling links")
	}
	writeTools(t, valid)
	winget := filepath.Join(valid, "winget.exe")
	check(t, os.WriteFile(winget, []byte("winget"), 0600))
	path := dir + ";" + valid
	if !hasFFmpeg(dir, path) || findWinget(path) != winget {
		t.Fatal("failed to continue PATH search")
	}
}

func TestFFmpegWinget(t *testing.T) {
	s, o, reg, _ := fixture(t)
	bin, local := t.TempDir(), t.TempDir()
	winget := filepath.Join(bin, "winget.exe")
	check(t, os.WriteFile(winget, []byte("fake"), 0600))
	cmd := wingetCommand(winget)
	want := []string{winget, "install", "--id", "Gyan.FFmpeg.Essentials", "--exact", "--source", "winget",
		"--accept-package-agreements", "--accept-source-agreements", "--disable-interactivity"}
	if !slices.Equal(cmd.Args, want) {
		t.Fatalf("unexpected winget command %v", cmd)
	}
	s.searchPath = func() string { return mergePath(bin, "", "", local) }
	started, calls := false, 0
	s.onFFmpeg = func() { started = true }
	s.installFFmpeg = func(ctx context.Context, exe string) error {
		calls++
		deadline, ok := ctx.Deadline()
		if !ok || time.Until(deadline) > 5*time.Minute || !started || exe != winget || reg.values == nil {
			t.Fatalf("unexpected winget invocation %s, deadline %v", exe, deadline)
		}
		expect(t, filepath.Join(o.dir, "Pane.exe"), "slim")
		if !openable(filepath.Join(s.desktop, "Pane.lnk")) {
			t.Fatal("expected shortcuts to be installed first")
		}
		return errors.New("offline")
	}
	slim := payload(t, "slim")
	check(t, installFixture(t, s, o, slim))
	if calls != 0 {
		t.Fatal("silent install default attempted winget")
	}
	o.installFFmpeg = true
	check(t, installFixture(t, s, o, slim))
	if calls != 1 {
		t.Fatal("missing winget opt-in")
	}
	s.payload = &setupPayload{files: zipFiles(t)}
	d := dialog{s: s, o: o}
	if !strings.Contains(d.completionText(), "winget install Gyan.FFmpeg") {
		t.Fatal("missing offline guidance")
	}
	writeTools(t, filepath.Join(local, "Microsoft", "WinGet", "Links"))
	if strings.Contains(d.completionText(), "winget") {
		t.Fatal("did not detect new WinGet links")
	}
	check(t, installFixture(t, s, o, slim))
	s.searchPath = func() string { return bin }
	check(t, installFixture(t, s, o, payload(t, "full", slices.Concat(payloadNames, ffmpegNames)...)))
	if calls != 1 {
		t.Fatal("unnecessary winget invocation")
	}
}

// The job regression uses two copies of this test process, never winget.
// Only the grandchild announces readiness, after both processes are running.
func TestWingetJobHelper(t *testing.T) {
	role := os.Getenv("PANE_TEST_WINGET_ROLE")
	switch role {
	case "parent":
		child := exec.Command(os.Args[0], "-test.run=^TestWingetJobHelper$")
		child.Env = append(os.Environ(), "PANE_TEST_WINGET_ROLE=child")
		child.SysProcAttr = &syscall.SysProcAttr{HideWindow: true, CreationFlags: windows.CREATE_NO_WINDOW}
		check(t, child.Start())
		defer child.Process.Release()
	case "child":
		ids := fmt.Sprintf("%d %d", os.Getppid(), os.Getpid())
		check(t, os.WriteFile("ready", []byte(ids), 0600))
	default:
		return
	}
	// Bound the helper's own lifetime even if job cleanup regresses.
	for deadline := time.Now().Add(30 * time.Second); time.Now().Before(deadline); {
		if data, err := os.ReadFile("exit-" + role); err == nil && len(data) != 0 {
			if string(data) == "error" {
				t.Fatal("simulated winget failure")
			}
			return
		}
		time.Sleep(10 * time.Millisecond)
	}
	t.Fatal("job helper timed out")
}

func TestWingetJobTree(t *testing.T) {
	exe, err := os.Executable()
	check(t, err)
	for _, mode := range []string{"cancel", "success", "error"} {
		t.Run(mode, func(t *testing.T) {
			dir := t.TempDir()
			cmd := exec.Command(exe, "-test.run=^TestWingetJobHelper$")
			cmd.Dir = dir
			cmd.Env = append(os.Environ(), "PANE_TEST_WINGET_ROLE=parent")
			ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
			done := make(chan struct{})
			var result error
			go func() {
				defer close(done)
				result = runWingetJob(ctx, cmd)
			}()
			defer func() {
				cancel()
				if t.Failed() {
					_ = os.WriteFile(filepath.Join(dir, "exit-child"), []byte("stop"), 0600)
					_ = os.WriteFile(filepath.Join(dir, "exit-parent"), []byte("stop"), 0600)
				}
				<-done
			}()
			var parent, child uint32
			for {
				data, err := os.ReadFile(filepath.Join(dir, "ready"))
				if err == nil {
					if _, err := fmt.Sscan(string(data), &parent, &child); err == nil {
						break
					}
				}
				select {
				case <-done:
					t.Fatalf("job exited before grandchild started: %v", result)
				case <-time.After(10 * time.Millisecond):
				}
			}
			var handles []windows.Handle
			for _, pid := range []uint32{parent, child} {
				h, err := windows.OpenProcess(windows.SYNCHRONIZE, false, pid)
				check(t, err)
				defer windows.CloseHandle(h)
				status, err := windows.WaitForSingleObject(h, 0)
				check(t, err)
				if status != uint32(windows.WAIT_TIMEOUT) {
					t.Fatalf("helper PID %d was not running", pid)
				}
				handles = append(handles, h)
			}
			if mode == "cancel" {
				cancel()
			} else {
				check(t, os.WriteFile(filepath.Join(dir, "exit-parent"), []byte(mode), 0600))
			}
			select {
			case <-done:
			case <-time.After(5 * time.Second):
				t.Fatal("job did not exit promptly")
			}
			if mode == "cancel" && !errors.Is(result, context.Canceled) ||
				mode == "success" && result != nil || mode == "error" && !errors.As(result, new(*exec.ExitError)) {
				t.Fatalf("unexpected job result: %v", result)
			}
			if uint32(cmd.Process.Pid) != parent || parent == child || !cmd.SysProcAttr.HideWindow || cmd.SysProcAttr.CreationFlags&windows.CREATE_NO_WINDOW == 0 {
				t.Fatal("unexpected job process tree or window flags")
			}
			for _, h := range handles {
				status, err := windows.WaitForSingleObject(h, 1000)
				check(t, err)
				if status != windows.WAIT_OBJECT_0 {
					t.Fatal("job left a process running")
				}
			}
			t.Logf("parent PID %d and grandchild PID %d exited", parent, child)
		})
	}
}

func TestDialogCloseCancelsWinget(t *testing.T) {
	s, o, _, _ := fixture(t)
	bin := t.TempDir()
	check(t, os.WriteFile(filepath.Join(bin, "winget.exe"), []byte("fake"), 0600))
	s.searchPath = func() string { return bin }
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	o.installFFmpeg = true
	d := dialog{s: s, o: o, busy: true, cancel: cancel}
	s.installFFmpeg = func(ctx context.Context, _ string) error {
		d.dispatch(0, 0x10, 0, 0)
		if !errors.Is(ctx.Err(), context.Canceled) {
			t.Fatal("dialog close did not cancel winget")
		}
		return ctx.Err()
	}
	s.tryFFmpeg(ctx, o.dir)
	if !d.closing || d.done {
		t.Fatal("dialog must wait for the worker on close")
	}
}

func TestDesktopPath(t *testing.T) {
	current, machine, user, local := t.TempDir(), t.TempDir(), t.TempDir(), t.TempDir()
	t.Setenv("PANE_TEST_USER", user)
	path := mergePath(current, machine, "%PANE_TEST_USER%;"+strings.ToUpper(current), local)
	if !slices.Equal(filepath.SplitList(path), []string{current, machine, user}) {
		t.Fatalf("unexpected merged PATH %s", path)
	}
	writeTools(t, user)
	if !hasFFmpeg(current, path) {
		t.Fatal("failed to detect tools on updated PATH")
	}
	cmd := desktopCommand(current, path)
	if !slices.Contains(cmd.Environ(), "PATH="+path) || cmd.Dir != current {
		t.Fatal("fresh PATH missing from Pane environment")
	}
}

func TestCLI(t *testing.T) {
	for _, arg := range []string{"--version", "--help"} {
		var out bytes.Buffer
		if run([]string{arg}, &out, &out) != 0 {
			t.Fatal(arg)
		}
		if arg == "--version" && out.String() != version.Format("pane-setup")+"\n" {
			t.Fatal(out.String())
		}
		if arg == "--help" && !strings.Contains(out.String(), "--uninstall") {
			t.Fatal(out.String())
		}
	}
	for _, args := range [][]string{{"--install", "--uninstall"}, {"--install", "--remove-data"}, {"--remove-data"},
		{"--install-ffmpeg", "--no-ffmpeg"}, {"--uninstall", "--install-ffmpeg"}, {"--isolated", "--install-ffmpeg"}} {
		var diag bytes.Buffer
		code := runAs("Pane-Setup.exe", args, &bytes.Buffer{}, &diag, func(string, options, bool) error {
			t.Fatal("invalid flag combination reached setup")
			return nil
		})
		if code != 2 || !strings.Contains(diag.String(), args[len(args)-1]) {
			t.Errorf("%v: exit %d, diagnostic %q", args, code, &diag)
		}
	}
	for _, flag := range []string{"", "--install-ffmpeg", "--no-ffmpeg"} {
		args := []string{"--install", "--silent"}
		if flag != "" {
			args = append(args, flag)
		}
		code := runAs("Pane-Setup.exe", args, io.Discard, io.Discard, func(_ string, o options, silent bool) error {
			if !silent || o.installFFmpeg != (flag == "--install-ffmpeg") || o.noFFmpeg != (flag == "--no-ffmpeg") {
				t.Fatalf("incorrect options %s: %+v", flag, o)
			}
			return nil
		})
		if code != 0 {
			t.Fatalf("rejected %v", args)
		}
	}
}

func checkUninstaller(t *testing.T, path string, size int64, identity string) {
	t.Helper()
	got := fileSize(t, path)
	if got <= 0 || got != size || got >= 10<<20 {
		t.Fatalf("uninstaller size %d, expected PE prefix of %d bytes", got, size)
	}
	module, err := windows.LoadLibraryEx(path, 0, windows.LOAD_LIBRARY_AS_DATAFILE)
	check(t, err)
	defer windows.FreeLibrary(module)
	for _, kind := range []windows.ResourceID{windows.RT_GROUP_ICON, windows.RT_VERSION, windows.RT_MANIFEST} {
		_, err := windows.FindResource(module, windows.ResourceID(1), kind)
		check(t, err)
	}
	for _, px := range []uintptr{32, 256} {
		icon, _, err := user32.NewProc("LoadImageW").Call(uintptr(module), 1, 1, px, px, 0)
		if icon == 0 {
			t.Fatalf("uninstaller icon %d: %v", px, err)
		}
		user32.NewProc("DestroyIcon").Call(icon)
	}
	n, err := windows.GetFileVersionInfoSize(path, nil)
	check(t, err)
	buf := make([]byte, n)
	check(t, windows.GetFileVersionInfo(path, 0, n, unsafe.Pointer(&buf[0])))
	out, err := exec.Command(path, "--version").CombinedOutput()
	if err != nil || strings.TrimSpace(string(out)) != identity {
		t.Fatalf("uninstaller identity: %v %s", err, out)
	}
	t.Logf("verified %d-byte uninstaller, icon, manifest, version and %s", got, out)
}

func TestSetupOverlay(t *testing.T) {
	base := filepath.Join(t.TempDir(), "pane-setup.exe")
	build := exec.Command("go", "build", "-mod=readonly", "-trimpath", "-buildvcs=false", "-ldflags=-s -w -H=windowsgui", "-o", base, ".")
	if out, err := build.CombinedOutput(); err != nil {
		t.Fatalf("build setup: %v %s", err, out)
	}
	peBytes, err := os.ReadFile(base)
	check(t, err)
	size := int64(len(peBytes))
	if _, err := pePrefixSize(bytes.NewReader(peBytes), size-1); err == nil {
		t.Fatal("accepted truncated PE")
	}
	if p, err := openPayload(base); err == nil {
		p.Close()
		t.Fatal("accepted PE without ZIP")
	}
	// PE32+ certificate table, file offset in the fifth data directory.
	signed := bytes.Clone(peBytes)
	offset := binary.LittleEndian.Uint32(signed[0x3c:]) + 24 + 112 + 4*8
	binary.LittleEndian.PutUint32(signed[offset:], uint32(size))
	if _, err := pePrefixSize(bytes.NewReader(signed), size); err == nil {
		t.Fatal("ignored security directory")
	}
	s, _, _, _ := fixture(t)
	check(t, os.WriteFile(s.self, payload(t, "zip only"), 0600))
	if p, err := openPayload(s.self); err == nil {
		p.Close()
		t.Fatal("accepted ZIP without PE")
	}
	writeOverlay(t, s.self, base, append(payload(t, "extra"), 1))
	if p, err := openPayload(s.self); err == nil {
		p.Close()
		t.Fatal("accepted trailing junk")
	}
	for _, mode := range []string{"slim", "full"} {
		t.Run(mode, func(t *testing.T) {
			s, o, _, _ := fixture(t)
			names := payloadNames
			if mode == "full" {
				names = slices.Concat(names, ffmpegNames)
			}
			writeOverlay(t, s.self, base, payload(t, mode, names...))
			p, err := openPayload(s.self)
			check(t, err)
			defer p.Close()
			if p.peEnd != size || hasBundledFFmpeg(p.files) != (mode == "full") {
				t.Fatalf("incorrect PE size %d or FFmpeg bundle", p.peEnd)
			}
			s.payload = p
			check(t, s.apply(context.Background(), o))
			for _, name := range names {
				expect(t, filepath.Join(o.dir, name), mode)
			}
			path := filepath.Join(o.dir, uninstaller)
			checkUninstaller(t, path, size, "pane-setup dev")
			got, err := os.ReadFile(path)
			check(t, err)
			if !bytes.Equal(got, peBytes) {
				t.Fatal("uninstaller differs from original PE")
			}
			d := dialog{s: s, o: o}
			if strings.Contains(d.completionText(), "winget") != (mode == "slim") {
				t.Fatal("incorrect completion advisory")
			}
			extra := filepath.Join(o.dir, "user.txt")
			check(t, os.WriteFile(extra, []byte("keep"), 0600))
			check(t, s.uninstall(o))
			expect(t, extra, "keep")
			absent(t, path)
			absent(t, filepath.Join(o.dir, "ffmpeg"))
			for _, name := range names {
				absent(t, filepath.Join(o.dir, name))
			}
		})
	}
}

// The release script points TEMP at its private staging directory. The real
// release executable uses memoryRegistry and cannot launch or stop programs.
func TestReleaseInstall(t *testing.T) {
	exe := os.Getenv("PANE_TEST_SETUP")
	if exe == "" {
		t.Skip("requires release setup")
	}
	dir := filepath.Join(t.TempDir(), "Pane")
	out, err := exec.Command(exe, "--install", "--silent", "--dir", dir, "--no-shortcuts", "--no-launch", "--isolated").CombinedOutput()
	if err != nil {
		t.Fatalf("isolated setup: %v %s", err, out)
	}
	p, err := openPayload(exe)
	check(t, err)
	defer p.Close()
	identity := os.Getenv("PANE_TEST_IDENTITY")
	checkUninstaller(t, filepath.Join(dir, uninstaller), p.peEnd, strings.Replace(identity, "pane-desktop", "pane-setup", 1))
	names := payloadNames
	bundle := os.Getenv("PANE_TEST_BUNDLE")
	if bundle == "" {
		bundle = "slim"
		if strings.HasSuffix(strings.ToLower(exe), "-full.exe") {
			bundle = "full"
		}
	}
	switch bundle {
	case "slim":
		absent(t, filepath.Join(dir, "ffmpeg"))
	case "full", "full-license":
		names = slices.Concat(payloadNames, ffmpegNames[:2])
		if bundle == "full-license" {
			names = append(names, ffmpegLicense)
		}
		for _, name := range ffmpegNames[:2] {
			out, err := exec.Command(filepath.Join(dir, name), "-version").CombinedOutput()
			if err != nil || !strings.HasPrefix(string(out), strings.TrimSuffix(filepath.Base(name), ".exe")+" version ") {
				t.Fatalf("installed %s: %v %s", name, err, out)
			}
			t.Log(strings.SplitN(string(out), "\n", 2)[0])
		}
	default:
		t.Fatal("unknown PANE_TEST_BUNDLE")
	}
	for _, name := range names {
		if fileSize(t, filepath.Join(dir, name)) == 0 {
			t.Fatalf("empty %s", name)
		}
	}
	out, err = exec.Command(filepath.Join(dir, "Pane.exe"), "--version").CombinedOutput()
	if err != nil || strings.TrimSpace(string(out)) != identity {
		t.Fatalf("installed Pane.exe: %v %s", err, out)
	}
	t.Logf("installed %s", out)
}

func TestReplaceFFmpegUpgradeReplacesHardLinksSafely(t *testing.T) {
	s, o, _, _ := fixture(t)
	o.desktop, o.menu = false, false
	check(t, installFixture(t, s, o, payload(t, "slim")))
	external := t.TempDir()
	writeTools(t, external)
	bin := filepath.Join(o.dir, "ffmpeg", "bin")
	check(t, os.MkdirAll(bin, 0700))
	for _, name := range []string{"ffmpeg.exe", "ffprobe.exe"} {
		check(t, os.Link(filepath.Join(external, name), filepath.Join(bin, name)))
	}
	full := slices.Concat(payloadNames, ffmpegNames)
	err := installFixture(t, s, o, payload(t, "v2", full...))
	if !errors.Is(err, errBundleConflict) || !errors.Is(err, errDir) {
		t.Fatalf("expected bundle conflict, got %v", err)
	}
	if strings.Contains(err.Error(), "outside Windows") {
		t.Fatalf("misleading folder prefix in bundle conflict message: %v", err)
	}
	expect(t, filepath.Join(o.dir, "Pane.exe"), "slim")
	o.replaceFFmpeg = true
	check(t, installFixture(t, s, o, payload(t, "v2", full...)))
	expect(t, filepath.Join(o.dir, "Pane.exe"), "v2")
	expect(t, filepath.Join(bin, "ffmpeg.exe"), "v2")
	expect(t, filepath.Join(bin, "ffprobe.exe"), "v2")
	// External original hard-link target must remain completely untouched.
	expect(t, filepath.Join(external, "ffmpeg.exe"), "local")
	expect(t, filepath.Join(external, "ffprobe.exe"), "local")
	m := readManifest(o.dir)
	if m == nil {
		t.Fatal("missing manifest after replaceFFmpeg upgrade")
	}
	for _, name := range ffmpegNames {
		if _, managed := m[name]; !managed {
			t.Fatalf("expected bundled FFmpeg %s in manifest after overwrite", name)
		}
	}
	// Subsequent Full upgrade should now succeed automatically without conflict.
	o.replaceFFmpeg = false
	check(t, installFixture(t, s, o, payload(t, "v3", full...)))
	expect(t, filepath.Join(o.dir, "Pane.exe"), "v3")
	expect(t, filepath.Join(bin, "ffmpeg.exe"), "v3")
}
