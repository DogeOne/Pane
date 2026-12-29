package main

import (
	"archive/zip"
	"bytes"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"testing"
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

func fixture(t *testing.T) (*setup, options, *memoryRegistry, *int) {
	t.Helper()
	root := t.TempDir()
	dir := filepath.Join(root, "Pane 安装")
	count := 0
	reg := new(memoryRegistry)
	s := &setup{
		self: filepath.Join(root, "setup.exe"), reg: reg,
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
	check(t, os.WriteFile(s.self, []byte("self"), 0600))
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
	check(t, s.install(o, payload(t, "old")))
	for _, name := range payloadNames {
		expect(t, filepath.Join(o.dir, name), "old")
	}
	expect(t, filepath.Join(o.dir, uninstaller), "self")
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
	for _, k := range []string{"NoModify", "NoRepair", "EstimatedSize"} {
		if reg.numbers[k] != 1 {
			t.Error(k)
		}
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
			if err := checkLinkID(name); err != nil {
				return err
			}
		}
		return nil
	}))
	check(t, os.WriteFile(s.self, []byte("self2"), 0600))
	check(t, s.install(o, payload(t, "new")))
	for _, name := range payloadNames {
		expect(t, filepath.Join(o.dir, name), "new")
	}
	expect(t, remove, "self2")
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

func checkLinkID(path string) error {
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
	if value.vt != 31 || windows.UTF16PtrToString(value.str) != "DogeOne.Pane" {
		return fmt.Errorf("missing AppUserModelID on %s", path)
	}
	return nil
}

func TestUninstallScopesLinksRunAndData(t *testing.T) {
	s, o, reg, _ := fixture(t)
	check(t, s.install(o, payload(t, "first")))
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
	check(t, s.install(o, payload(t, "installed")))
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
	check(t, s.install(o, payload(t, "installed")))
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
	check(t, s.install(o, payload(t, "one")))
	s.self = filepath.Join(o.dir, uninstaller)
	called := false
	s.cleanup = func(dir string) error { called = dir == o.dir; return nil }
	var diag bytes.Buffer
	code := runAs(s.self, []string{"--silent", "--remove-data"}, &bytes.Buffer{}, &diag,
		func(self string, parsed options, silent bool) error {
			if self != s.self || !silent || !parsed.uninstall || !parsed.removeData || parsed.dir != o.dir {
				t.Fatalf("unexpected options: %+v", parsed)
			}
			return s.apply(parsed)
		})
	if code != 0 || diag.Len() != 0 {
		t.Fatalf("uninstaller returned %d: %s", code, &diag)
	}
	if !called {
		t.Fatal("expected deferred cleanup")
	}
	expect(t, s.self, "self")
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
		if err := s.install(o, payload(t, "bad")); !errors.Is(err, errDir) {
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
		if s.install(o, payload(t, "bad", append(slices.Clone(payloadNames), name)...)) == nil {
			t.Errorf("accepted %q", name)
		}
	}
	if s.install(o, payload(t, "bad", "Pane.exe")) == nil || s.install(o, nil) == nil {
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
	check(t, s.install(o, payload(t, "first")))
	f, err := os.Open(filepath.Join(o.dir, "panectl.exe"))
	check(t, err)
	defer f.Close()
	if err = s.install(o, payload(t, "replacement")); err == nil {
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
	if err := s.install(o, payload(t, "new")); !errors.Is(err, errDir) {
		t.Fatal(err)
	}
	expect(t, path, "keep")
	if *stops != 0 || reg.values != nil {
		t.Fatal("changed unrelated installation")
	}
}

func TestNativeDialogDefaults(t *testing.T) {
	s, o, _, _ := fixture(t)
	o.launch = true
	for _, remove := range []bool{false, true} {
		o.uninstall = remove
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
			for _, dpi := range []uintptr{96, 144, 192} {
				d.layout(dpi, 0)
				if d.logo == 0 || d.font == 0 || d.heading == 0 {
					return fmt.Errorf("missing setup graphics at %d DPI", dpi)
				}
			}
			want := map[int]uintptr{idDesktop: 1, idMenu: 1, idLaunch: 1}
			if remove {
				want = map[int]uintptr{idData: 0}
			}
			for id, value := range want {
				actual, _, _ := send.Call(d.handle(id), 0xf0, 0, 0)
				if d.handle(id) == 0 || actual != value {
					return fmt.Errorf("checkbox %d = %d", id, actual)
				}
			}
			return nil
		}))
	}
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
	for _, args := range [][]string{{"--install", "--uninstall"}, {"--install", "--remove-data"}, {"--remove-data"}} {
		var diag bytes.Buffer
		code := runAs("Pane-Setup.exe", args, &bytes.Buffer{}, &diag, func(string, options, bool) error {
			t.Fatal("invalid flag combination reached setup")
			return nil
		})
		if code != 2 || !strings.Contains(diag.String(), args[len(args)-1]) {
			t.Errorf("%v: exit %d, diagnostic %q", args, code, &diag)
		}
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
	out, err = exec.Command(filepath.Join(dir, "Pane.exe"), "--version").CombinedOutput()
	if err != nil || strings.TrimSpace(string(out)) != os.Getenv("PANE_TEST_IDENTITY") {
		t.Fatalf("installed Pane.exe: %v %s", err, out)
	}
	t.Logf("installed %s", out)
}
