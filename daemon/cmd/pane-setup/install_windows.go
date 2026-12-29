package main

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"slices"
	"strings"

	"golang.org/x/sys/windows"
)

const uninstaller = "Pane-Uninstall.exe"
const legacyReadme = "README_ZH.md"

type setup struct {
	self, desktop, programs, data string
	reg                           registryStore
	stop                          func(string) error
	cleanup                       func(string) error
	payload                       *setupPayload
	searchPath                    func() string
	installFFmpeg                 func(context.Context, string) error
	onFFmpeg                      func()
}

type options struct {
	dir                                          string
	uninstall, removeData, desktop, menu, launch bool
	installFFmpeg, noFFmpeg                      bool
}

func containsPath(dir, path string) bool {
	rel, err := filepath.Rel(dir, path)
	return err == nil && rel != "." && filepath.IsLocal(rel)
}

// Require both the named and resolved path to be inside the selected tree.
// Missing shortcut/Run targets are allowed, but never walk through junctions.
func inside(dir, path string) bool {
	if !filepath.IsAbs(path) || !containsPath(dir, path) {
		return false
	}
	for p := filepath.Clean(path); ; p = filepath.Dir(p) {
		attrs, err := windows.GetFileAttributes(wide(p))
		if err == nil && attrs&windows.FILE_ATTRIBUTE_REPARSE_POINT != 0 {
			return false
		}
		if err != nil && !os.IsNotExist(err) {
			return false
		}
		if strings.EqualFold(dir, p) {
			return true
		}
		if filepath.Dir(p) == p {
			return false
		}
	}
}

// Installed executables are always at the top level. A portable copy in a
// subfolder belongs to a different installation even if its name matches.
func directChild(dir, path string) bool {
	dir, path = filepath.Clean(dir), filepath.Clean(path)
	return strings.EqualFold(filepath.Dir(path), dir) && inside(dir, path)
}

var errDir = errors.New("choose a dedicated local application folder outside Windows and Pane's data folder")

func sharedRoots(win string) []string {
	profile, roaming := os.Getenv("USERPROFILE"), os.Getenv("APPDATA")
	start := filepath.Join(roaming, "Microsoft", "Windows", "Start Menu")
	roots := []string{
		profile, os.Getenv("LOCALAPPDATA"), filepath.Join(os.Getenv("LOCALAPPDATA"), "Programs"), roaming,
		filepath.Join(profile, "Desktop"), filepath.Join(profile, "Documents"), filepath.Join(profile, "Downloads"),
		start, filepath.Join(start, "Programs"), os.Getenv("ProgramFiles"), os.Getenv("ProgramFiles(x86)"),
		os.Getenv("ProgramData"), os.Getenv("SystemDrive") + `\Users`, filepath.VolumeName(win) + `\Users`,
	}
	// A redirected known folder can differ from its conventional profile path.
	for _, id := range []*windows.KNOWNFOLDERID{
		windows.FOLDERID_Profile, windows.FOLDERID_UserProfiles, windows.FOLDERID_LocalAppData,
		windows.FOLDERID_UserProgramFiles, windows.FOLDERID_RoamingAppData, windows.FOLDERID_Desktop,
		windows.FOLDERID_Documents, windows.FOLDERID_Downloads, windows.FOLDERID_StartMenu,
		windows.FOLDERID_Programs, windows.FOLDERID_ProgramFiles, windows.FOLDERID_ProgramFilesX86,
		windows.FOLDERID_ProgramData,
	} {
		if path, err := windows.KnownFolderPath(id, windows.KF_FLAG_DONT_VERIFY); err == nil {
			roots = append(roots, path)
			if id == windows.FOLDERID_LocalAppData || id == windows.FOLDERID_StartMenu {
				roots = append(roots, filepath.Join(path, "Programs"))
			}
		}
	}
	return roots
}

// Compare names even before creation, and file identities for short-name aliases.
func matchesFolder(path string, info os.FileInfo, roots []string) bool {
	for _, root := range roots {
		if !filepath.IsAbs(root) || len(filepath.VolumeName(root)) != 2 {
			continue
		}
		if strings.EqualFold(path, filepath.Clean(root)) {
			return true
		}
		if info != nil {
			if other, err := os.Stat(root); err == nil && os.SameFile(info, other) {
				return true
			}
		}
	}
	return false
}

func validateDir(dir string, data ...string) error {
	roaming, err := windows.KnownFolderPath(windows.FOLDERID_RoamingAppData, windows.KF_FLAG_DONT_VERIFY)
	if err != nil {
		return err
	}
	data = append(data, filepath.Join(roaming, "Pane"), filepath.Join(os.Getenv("APPDATA"), "Pane"))
	return validateFolder(dir, data...)
}

// Shared roots themselves are off limits. Windows and the supplied data
// directories also exclude all descendants, including yet-to-be-created ones.
func validateFolder(dir string, data ...string) error {
	if !filepath.IsAbs(dir) || len(filepath.VolumeName(dir)) != 2 || !filepath.IsLocal(dir[3:]) || strings.ContainsAny(dir[2:], "\x00:*\"<>?|") {
		return errDir
	}
	for _, part := range strings.Split(filepath.FromSlash(dir[3:]), `\`) {
		if strings.HasSuffix(part, ".") || strings.HasSuffix(part, " ") {
			return errDir
		}
	}
	dir = filepath.Clean(dir)
	if filepath.Dir(dir) == dir {
		return errDir
	}
	win, err := windows.GetWindowsDirectory()
	if err != nil {
		return err
	}
	system, err := os.Stat(win)
	if err != nil {
		return err
	}
	roots := sharedRoots(win)
	for p := dir; filepath.Dir(p) != p; p = filepath.Dir(p) {
		if strings.EqualFold(p, win) || strings.EqualFold(p[2:], `\Windows`) {
			return errDir
		}
		var fi os.FileInfo
		attrs, err := windows.GetFileAttributes(wide(p))
		if err == nil {
			if attrs&windows.FILE_ATTRIBUTE_REPARSE_POINT != 0 || attrs&windows.FILE_ATTRIBUTE_DIRECTORY == 0 {
				return errDir
			}
			fi, err = os.Stat(p)
			if err != nil {
				return err
			}
			if os.SameFile(fi, system) {
				return errDir
			}
		} else if !os.IsNotExist(err) {
			return err
		}
		if (p == dir && matchesFolder(p, fi, roots)) || matchesFolder(p, fi, data) {
			return errDir
		}
	}
	return nil
}

func writeFile(path string, src io.ReadCloser) (int64, error) {
	defer src.Close()
	dst, err := os.OpenFile(path, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0644)
	if err != nil {
		return 0, err
	}
	n, err := io.Copy(dst, src)
	return n, errors.Join(err, dst.Close())
}

func (s *setup) install(o options) (err error) {
	if err := validateDir(o.dir, s.data); err != nil {
		return err
	}
	dir := filepath.Clean(o.dir)
	// A first install must not overwrite a user's README or stop a
	// development build merely because its parent was picked by mistake.
	location, err := s.reg.location()
	if err != nil {
		return err
	}
	upgrade := strings.EqualFold(filepath.Clean(location), dir)
	names := []string{uninstaller}
	for _, f := range s.payload.files {
		names = append(names, f.Name)
	}
	for _, name := range names {
		path := filepath.Join(dir, name)
		// Check parents even when the destination does not exist yet. In
		// particular, ffmpeg or bin could be a junction to another tree.
		if !inside(dir, path) {
			return fmt.Errorf("%w (%s)", errDir, name)
		}
		info, e := os.Lstat(path)
		if os.IsNotExist(e) {
			continue
		}
		if e != nil {
			return e
		}
		if !upgrade || !info.Mode().IsRegular() {
			return fmt.Errorf("%w (%s)", errDir, name)
		}
	}
	if err = os.MkdirAll(dir, 0755); err != nil {
		return err
	}
	stage, err := os.MkdirTemp(dir, ".pane-")
	if err != nil {
		return err
	}
	defer os.RemoveAll(stage)
	bundled := hasBundledFFmpeg(s.payload.files)
	if bundled {
		if err = os.MkdirAll(filepath.Join(stage, "ffmpeg", "bin"), 0755); err != nil {
			return err
		}
	}
	var total int64
	for _, f := range s.payload.files {
		r, err := f.Open()
		if err != nil {
			return err
		}
		n, err := writeFile(filepath.Join(stage, f.Name), r)
		if err != nil {
			return err
		}
		total += n
	}
	// A retry from the dialog may already have copied the PE once.
	if _, err = s.payload.Seek(0, io.SeekStart); err != nil {
		return err
	}
	prefix := io.LimitReader(s.payload.File, s.payload.peEnd)
	n, err := writeFile(filepath.Join(stage, uninstaller), io.NopCloser(prefix))
	if err != nil {
		return err
	}
	if n != s.payload.peEnd {
		return io.ErrUnexpectedEOF
	}
	total += n

	// All CRC checks and the self-copy finish before an upgrade stops the app.
	if bundled {
		for _, name := range []string{"ffmpeg", "ffmpeg/bin"} {
			path := filepath.Join(dir, name)
			if !inside(dir, path) {
				return errDir
			}
			if e := os.Mkdir(path, 0755); e == nil {
				// Only clean up directories created here on rollback.
				defer func() {
					if err != nil {
						_ = removeEmpty(path)
					}
				}()
			} else if !os.IsExist(e) {
				return e
			}
			// Keep a directory handle open across stop and replacement so
			// Windows cannot rename a parent out from under the nested files.
			parent, e := os.OpenRoot(path)
			if e != nil {
				return e
			}
			defer parent.Close()
			if !inside(dir, path) {
				return errDir
			}
		}
	}
	if upgrade {
		if err = s.stop(dir); err != nil {
			return err
		}
	}
	if err = replaceFiles(dir, stage, names, upgrade, func() error { return s.register(dir, total) }); err != nil {
		return err
	}
	return s.shortcuts(dir, o.desktop, o.menu, false)
}

// Replace files with same-volume renames. Keep a backup of each old file
// until every new file is in place, so locked files cannot split an upgrade.
func replaceFiles(dir, stage string, names []string, upgrade bool, register func() error) (err error) {
	var replaced []string
	defer func() {
		if err == nil {
			return
		}
		for _, name := range replaced {
			path := filepath.Join(dir, name)
			backup := filepath.Join(stage, name+".old")
			if _, e := os.Stat(backup); e == nil {
				err = errors.Join(err, os.Rename(backup, path))
			} else {
				err = errors.Join(err, os.Remove(path))
			}
		}
	}()
	for _, name := range names {
		path := filepath.Join(dir, name)
		if old, e := os.Open(path); e == nil {
			if _, err = writeFile(filepath.Join(stage, name+".old"), old); err != nil {
				return err
			}
		} else if !os.IsNotExist(e) {
			return e
		}
		if err = os.Rename(filepath.Join(stage, name), path); err != nil {
			return err
		}
		replaced = append(replaced, name)
	}
	if upgrade {
		// Older installers shipped the Chinese guide under a separate name.
		// Keep it with the other backups until registration succeeds.
		path := filepath.Join(dir, legacyReadme)
		info, e := os.Lstat(path)
		if e != nil && !os.IsNotExist(e) {
			return e
		}
		if e == nil && info.Mode().IsRegular() && directChild(dir, path) {
			if err = os.Rename(path, filepath.Join(stage, legacyReadme+".old")); err != nil {
				return err
			}
			replaced = append(replaced, legacyReadme)
		}
	}
	return register()
}

func removeEmpty(dir string) error {
	err := os.Remove(dir)
	if os.IsNotExist(err) || errors.Is(err, windows.ERROR_DIR_NOT_EMPTY) {
		return nil
	}
	return err
}

func (s *setup) uninstall(o options) error {
	if err := validateDir(o.dir, s.data); err != nil {
		return err
	}
	dir := filepath.Clean(o.dir)
	exe := filepath.Join(dir, uninstaller)
	location, err := s.reg.location()
	if err != nil {
		return err
	}
	if !strings.EqualFold(filepath.Clean(location), dir) {
		return errors.New("no Pane installation in this folder")
	}
	if err = s.stop(dir); err != nil {
		return err
	}
	if err = s.shortcuts(dir, true, true, true); err != nil {
		return err
	}
	for _, name := range slices.Concat(payloadNames, ffmpegNames, []string{legacyReadme}) {
		path := filepath.Join(dir, name)
		if !inside(dir, path) {
			continue
		}
		info, e := os.Lstat(path)
		if os.IsNotExist(e) {
			continue
		}
		if e != nil {
			return e
		}
		if !info.Mode().IsRegular() {
			continue
		}
		if err = os.Remove(path); err != nil && !os.IsNotExist(err) {
			return err
		}
	}
	for _, name := range []string{"ffmpeg/bin", "ffmpeg"} {
		path := filepath.Join(dir, name)
		if info, e := os.Lstat(path); e == nil && info.IsDir() && inside(dir, path) {
			if err = removeEmpty(path); err != nil {
				return err
			}
		}
	}
	if err = s.unregister(dir); err != nil {
		return err
	}
	if o.removeData {
		if err = validateFolder(s.data); err != nil {
			return err
		}
		if err = os.RemoveAll(s.data); err != nil {
			return err
		}
	}
	if strings.EqualFold(s.self, exe) {
		return s.cleanup(dir)
	}
	if err = os.Remove(exe); err != nil && !os.IsNotExist(err) {
		return err
	}
	return removeEmpty(dir)
}

func (s setup) run(o options, silent bool) error {
	if !o.uninstall {
		p, err := openPayload(s.self)
		if err != nil {
			return err
		}
		defer p.Close()
		s.payload = p
	}
	if silent {
		return s.apply(context.Background(), o)
	}
	return inSTA(func() error { return s.dialog(o) })
}

func (s *setup) apply(ctx context.Context, o options) error {
	if o.uninstall {
		return s.uninstall(o)
	}
	if err := s.install(o); err != nil {
		return err
	}
	if o.installFFmpeg && !o.noFFmpeg && !hasBundledFFmpeg(s.payload.files) {
		s.tryFFmpeg(ctx, o.dir)
	}
	if o.launch && ctx.Err() == nil {
		return launchDesktop(o.dir, s.searchPath())
	}
	return nil
}
