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

func TestInstalledUninstallerDelegatesLastFile(t *testing.T) {
	s, o, _, _ := fixture(t)
	o.desktop, o.menu = false, false
	check(t, s.install(o, payload(t, "one")))
	s.self = filepath.Join(o.dir, uninstaller)
	called := false
	s.cleanup = func(dir string) error { called = dir == o.dir; return nil }
	check(t, s.uninstall(o))
	if !called {
		t.Fatal("expected deferred cleanup")
	}
	expect(t, s.self, "self")
	absent(t, filepath.Join(o.dir, "Pane.exe"))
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
