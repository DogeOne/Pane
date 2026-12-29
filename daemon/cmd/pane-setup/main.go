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
	fs := flag.NewFlagSet("pane-setup", flag.ContinueOnError)
	fs.SetOutput(out)
	showVersion := fs.Bool("version", false, "print build identity")
	install := fs.Bool("install", false, "install or update Pane")
	remove := fs.Bool("uninstall", false, "uninstall Pane")
	silent := fs.Bool("silent", false, "run without dialogs")
	dir := fs.String("dir", "", "installation folder")
	noLinks := fs.Bool("no-shortcuts", false, "skip Desktop and Start Menu shortcuts")
	noLaunch := fs.Bool("no-launch", false, "do not start Pane after installation")
	removeData := fs.Bool("remove-data", false, "also remove pairings and settings on uninstall")
	isolated := fs.Bool("isolated", false, "verify extraction into a new temporary folder without shell, process or registry changes")
	fs.Usage = func() {
		fmt.Fprintln(out, "Usage: Pane-Setup [--install | --uninstall] [options]")
		fs.PrintDefaults()
	}
	if err := fs.Parse(args); err == flag.ErrHelp {
		return 0
	} else if err != nil || fs.NArg() != 0 || (*install && *remove) || (*removeData && !*remove) {
		return 2
	}
	if *showVersion {
		fmt.Fprintln(out, version.Format("pane-setup"))
		return 0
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
	self, err := os.Executable()
	if err != nil {
		fmt.Fprintln(diag, err)
		return 1
	}
	if !*install && strings.EqualFold(filepath.Base(self), uninstaller) {
		o.uninstall = true
	}
	if *isolated {
		if !*install || !*silent || !*noLinks || !*noLaunch || !inside(filepath.Clean(os.TempDir()), o.dir) {
			fmt.Fprintln(diag, "isolated installs require a new temp folder, --install --silent --no-shortcuts --no-launch")
			return 2
		}
		if _, err = os.Lstat(o.dir); !os.IsNotExist(err) {
			return 2
		}
		s := setup{self: self, reg: &memoryRegistry{}, stop: func(string) error { return nil }}
		err = s.apply(o)
	} else {
		var s setup
		s, err = userSetup(self, &o, *silent)
		if err == nil {
			// Defer the short-lived helper until after the completion dialog.
			var pending string
			s.cleanup = func(dir string) error { pending = dir; return nil }
			if *silent {
				err = s.apply(o)
			} else {
				err = inSTA(func() error { return s.dialog(o) })
			}
			if err == nil && pending != "" {
				err = cleanupOnExit(pending)
			}
		}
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

func userSetup(self string, o *options, silent bool) (setup, error) {
	s := setup{self: self, reg: currentUser{}, stop: stopDesktop}
	if o.uninstall && o.dir == "" {
		if strings.EqualFold(filepath.Base(self), uninstaller) {
			o.dir = filepath.Dir(self)
		} else {
			location, err := s.reg.location()
			if err != nil {
				return s, err
			}
			if location == "" {
				return s, errors.New("Pane is not installed")
			}
			o.dir = location
		}
	}
	if o.dir == "" {
		// Prefer the registered folder for an in-place upgrade.
		previous, err := s.reg.location()
		if err != nil {
			return s, err
		}
		if previous != "" && validateDir(previous) == nil {
			o.dir = previous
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
