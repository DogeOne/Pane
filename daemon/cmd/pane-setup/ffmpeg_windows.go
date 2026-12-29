package main

import (
	"context"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"syscall"
	"time"

	"golang.org/x/sys/windows"
	"golang.org/x/sys/windows/registry"
)

func registryPath(root registry.Key, key string) string {
	k, err := registry.OpenKey(root, key, registry.QUERY_VALUE)
	if err != nil {
		return ""
	}
	defer k.Close()
	value, _, err := k.GetStringValue("Path")
	if err != nil {
		return ""
	}
	return value
}

func refreshedPath() string {
	machine := registryPath(registry.LOCAL_MACHINE, `SYSTEM\CurrentControlSet\Control\Session Manager\Environment`)
	user := registryPath(registry.CURRENT_USER, "Environment")
	return mergePath(os.Getenv("PATH"), machine, user, os.Getenv("LOCALAPPDATA"))
}

// Keep inherited tool directories and their precedence. A running installer
// does not receive PATH edits from winget, even after WM_SETTINGCHANGE.
func mergePath(current, machine, user, local string) string {
	machine, _ = registry.ExpandString(machine)
	user, _ = registry.ExpandString(user)
	paths := []string{current, machine, user}
	// Fall back to WinGet links even if winget hasn't published that PATH
	// change yet. Only add the directory when the pair can actually be used.
	links := filepath.Join(local, "Microsoft", "WinGet", "Links")
	if filepath.IsAbs(local) && hasFFmpeg("", links) {
		paths = append(paths, links)
	}
	var dirs []string
	seen := map[string]bool{}
	for _, path := range paths {
		for _, dir := range filepath.SplitList(path) {
			key := strings.ToLower(filepath.Clean(dir))
			if dir == "" || seen[key] {
				continue
			}
			seen[key] = true
			if strings.Contains(dir, ";") {
				dir = `"` + dir + `"`
			}
			dirs = append(dirs, dir)
		}
	}
	return strings.Join(dirs, ";")
}

// A dangling WinGet link can appear in a directory listing. Check that
// opening the target works, without executing anything during detection.
func openable(path string) bool {
	f, err := os.Open(path)
	if err != nil {
		return false
	}
	defer f.Close()
	info, err := f.Stat()
	return err == nil && info.Mode().IsRegular()
}

func hasFFmpeg(dir, path string) bool {
	dirs := append([]string{dir, filepath.Join(dir, "ffmpeg", "bin")}, filepath.SplitList(path)...)
	for _, d := range dirs {
		if filepath.IsAbs(d) && openable(filepath.Join(d, "ffmpeg.exe")) && openable(filepath.Join(d, "ffprobe.exe")) {
			return true
		}
	}
	return false
}

func findWinget(path string) string {
	for _, dir := range filepath.SplitList(path) {
		exe := filepath.Join(dir, "winget.exe")
		if filepath.IsAbs(dir) && openable(exe) {
			return exe
		}
	}
	return ""
}

func (s *setup) tryFFmpeg(ctx context.Context, dir string) {
	path := s.searchPath()
	if ctx.Err() != nil || hasFFmpeg(dir, path) {
		return
	}
	winget := findWinget(path)
	if winget == "" {
		return
	}
	if s.onFFmpeg != nil {
		s.onFFmpeg()
	}
	ctx, cancel := context.WithTimeout(ctx, 5*time.Minute)
	defer cancel()
	// Pane is already installed. Completion and launch use a fresh PATH
	// regardless of winget's exit code (including offline and timeout).
	_ = s.installFFmpeg(ctx, winget)
}

func runWinget(ctx context.Context, exe string) error {
	return wingetCommand(ctx, exe).Run()
}

func wingetCommand(ctx context.Context, exe string) *exec.Cmd {
	cmd := exec.CommandContext(ctx, exe, "install", "--id", "Gyan.FFmpeg.Essentials",
		"--exact", "--source", "winget", "--accept-package-agreements",
		"--accept-source-agreements", "--disable-interactivity")
	cmd.SysProcAttr = &syscall.SysProcAttr{HideWindow: true, CreationFlags: windows.CREATE_NO_WINDOW}
	return cmd
}

func desktopCommand(dir, path string) *exec.Cmd {
	cmd := exec.Command(filepath.Join(dir, "Pane.exe"))
	cmd.Dir = dir
	// os/exec keeps the last value for duplicate environment keys on Windows.
	cmd.Env = append(os.Environ(), "PATH="+path)
	return cmd
}

func launchDesktop(dir, path string) error {
	cmd := desktopCommand(dir, path)
	if err := cmd.Start(); err != nil {
		return err
	}
	return cmd.Process.Release()
}
