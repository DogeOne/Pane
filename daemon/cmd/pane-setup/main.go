//go:build windows

// Command pane-setup installs or removes Pane for the current Windows user.
package main

import (
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"

	"golang.org/x/sys/windows"
	"pane/daemon/internal/version"
)

func main() { os.Exit(run(os.Args[1:], os.Stdout, os.Stderr)) }

func run(args []string, out, diag io.Writer) int {
	self, err := os.Executable()
	if err != nil {
		fmt.Fprintln(diag, err)
		return 1
	}
	return runAs(self, args, out, diag, runUserSetup)
}

func runAs(self string, args []string, out, diag io.Writer, execute func(string, options, bool) error) int {
	fs := flag.NewFlagSet("pane-setup", flag.ContinueOnError)
	fs.SetOutput(diag)
	showVersion := fs.Bool("version", false, "print build identity")
	install := fs.Bool("install", false, "install or update Pane")
	remove := fs.Bool("uninstall", false, "uninstall Pane")
	silent := fs.Bool("silent", false, "run without dialogs")
	dir := fs.String("dir", "", "installation folder")
	noLinks := fs.Bool("no-shortcuts", false, "skip Desktop and Start Menu shortcuts")
	noLaunch := fs.Bool("no-launch", false, "do not start Pane after installation")
	installFFmpeg := fs.Bool("install-ffmpeg", false, "use winget if FFmpeg is missing (off by default in silent mode)")
	noFFmpeg := fs.Bool("no-ffmpeg", false, "skip optional winget installation")
	removeData := fs.Bool("remove-data", false, "also remove pairings and settings on uninstall")
	isolated := fs.Bool("isolated", false, "verify extraction into a new temporary folder without shell, process or registry changes")
	fs.Usage = func() {
		fmt.Fprintln(out, "Usage: Pane-Setup [--install | --uninstall] [--install-ffmpeg | --no-ffmpeg] [options]")
		fs.SetOutput(out)
		fs.PrintDefaults()
	}
	if err := fs.Parse(args); err == flag.ErrHelp {
		return 0
	} else if err != nil {
		return 2
	}
	if fs.NArg() != 0 {
		fmt.Fprintln(diag, "unexpected arguments. Run Pane-Setup --help.")
		return 2
	}
	if *install && *remove {
		fmt.Fprintln(diag, "--install and --uninstall cannot be combined")
		return 2
	}
	if *installFFmpeg && *noFFmpeg {
		fmt.Fprintln(diag, "--install-ffmpeg and --no-ffmpeg cannot be combined")
		return 2
	}
	explicitDir := false
	fs.Visit(func(f *flag.Flag) {
		if f.Name == "dir" {
			explicitDir = true
		}
	})
	if explicitDir && *dir == "" {
		fmt.Fprintln(diag, errDir)
		return 2
	}

	o := options{dir: *dir, uninstall: *remove, removeData: *removeData, desktop: !*noLinks, menu: !*noLinks, launch: !*noLaunch}
	o.installFFmpeg, o.noFFmpeg = *installFFmpeg, *noFFmpeg
	if !*install && strings.EqualFold(filepath.Base(self), uninstaller) {
		o.uninstall = true
		if o.dir == "" {
			o.dir = filepath.Dir(self)
		}
	}
	if o.removeData && !o.uninstall {
		fmt.Fprintln(diag, "--remove-data requires --uninstall or Pane-Uninstall.exe")
		return 2
	}
	if o.uninstall && (*installFFmpeg || *noFFmpeg) {
		fmt.Fprintln(diag, "--install-ffmpeg and --no-ffmpeg require installation")
		return 2
	}
	if *showVersion {
		fmt.Fprintln(out, version.Format("pane-setup"))
		return 0
	}
	var err error
	if *isolated {
		if !*install || !*silent || !*noLinks || !*noLaunch || *installFFmpeg || !inside(filepath.Clean(os.TempDir()), o.dir) {
			fmt.Fprintln(diag, "isolated installs require a new temp folder, --install --silent --no-shortcuts --no-launch and no --install-ffmpeg")
			return 2
		}
		if _, err = os.Lstat(o.dir); !os.IsNotExist(err) {
			fmt.Fprintln(diag, "--isolated requires a new temporary folder")
			return 2
		}
		s := setup{self: self, reg: &memoryRegistry{}, stop: func(string) error { return nil }}
		err = s.run(o, true)
	} else {
		err = execute(self, o, *silent)
	}
	if err != nil {
		if !*silent && !*isolated {
			alert(0, localized("Setup failed. ", "安装程序出错。")+err.Error(), windows.MB_ICONERROR)
		}
		fmt.Fprintln(diag, err)
		return 1
	}
	return 0
}

func runUserSetup(self string, o options, silent bool) error {
	s, err := userSetup(self, &o, silent)
	if err != nil {
		return err
	}
	// Defer the short-lived helper until after the completion dialog.
	var pending string
	s.cleanup = func(dir string) error { pending = dir; return nil }
	err = s.run(o, silent)
	if err == nil && pending != "" {
		return cleanupOnExit(pending)
	}
	return err
}

func userSetup(self string, o *options, silent bool) (setup, error) {
	s := setup{self: self, reg: currentUser{}, stop: stopDesktop, searchPath: refreshedPath, installFFmpeg: runWinget}
	if o.dir == "" {
		// Prefer the registered folder for an in-place upgrade.
		previous, err := s.reg.location()
		if err != nil {
			return s, err
		}
		if previous != "" && validateDir(previous) == nil {
			o.dir = previous
		} else if o.uninstall {
			return s, errors.New("Pane is not installed in a valid location")
		}
	}
	if o.dir == "" {
		local, err := windows.KnownFolderPath(windows.FOLDERID_LocalAppData, 0)
		if err != nil {
			return s, err
		}
		o.dir = filepath.Join(local, "Programs", "Pane")
	}
	var err error
	if !silent || o.uninstall || o.desktop || o.menu {
		s.desktop, err = windows.KnownFolderPath(windows.FOLDERID_Desktop, windows.KF_FLAG_DONT_VERIFY)
		if err != nil {
			return s, err
		}
		s.programs, err = windows.KnownFolderPath(windows.FOLDERID_Programs, windows.KF_FLAG_DONT_VERIFY)
		if err != nil {
			return s, err
		}
	}
	roaming, err := windows.KnownFolderPath(windows.FOLDERID_RoamingAppData, windows.KF_FLAG_DONT_VERIFY)
	if err != nil {
		return s, err
	}
	s.data = filepath.Join(roaming, "Pane")
	return s, nil
}
