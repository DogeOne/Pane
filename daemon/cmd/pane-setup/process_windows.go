package main

import (
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"syscall"
	"unsafe"

	"golang.org/x/sys/windows"
)

func desktopName(name string) bool {
	return strings.EqualFold(name, "Pane.exe") || strings.EqualFold(name, "pane-desktop.exe")
}

func installedDesktop(dir, path string) bool {
	return desktopName(filepath.Base(path)) && directChild(dir, path)
}

func stopDesktop(dir string) error {
	snap, err := windows.CreateToolhelp32Snapshot(windows.TH32CS_SNAPPROCESS, 0)
	if err != nil {
		return err
	}
	defer windows.CloseHandle(snap)
	var entry windows.ProcessEntry32
	entry.Size = uint32(unsafe.Sizeof(entry))
	for err = windows.Process32First(snap, &entry); err == nil; err = windows.Process32Next(snap, &entry) {
		if desktopName(windows.UTF16ToString(entry.ExeFile[:])) {
			if e := stopOne(dir, entry.ProcessID); e != nil {
				return e
			}
		}
	}
	if err == windows.ERROR_NO_MORE_FILES {
		return nil
	}
	return err
}

var setupQuit, _, _ = user32.NewProc("RegisterWindowMessageW").Call(uintptr(unsafe.Pointer(wide("DogeOne.Pane.SetupQuit"))))

var closeWindow = windows.NewCallback(func(hwnd windows.HWND, pid uintptr) uintptr {
	var owner uint32
	if _, err := windows.GetWindowThreadProcessId(hwnd, &owner); err == nil && owner == uint32(pid) {
		user32.NewProc("PostMessageW").Call(uintptr(hwnd), 0x10, 0, 0) // WM_CLOSE
		// Pane normally minimizes on WM_CLOSE. Ask newer builds to flush
		// their ledgers and quit through the regular tray shutdown path.
		if setupQuit != 0 {
			user32.NewProc("PostMessageW").Call(uintptr(hwnd), setupQuit, 0, 0)
		}
	}
	return 1
})

func stopOne(dir string, pid uint32) error {
	// Check and terminate via the same handle so PID reuse cannot change the target.
	h, err := windows.OpenProcess(windows.PROCESS_QUERY_LIMITED_INFORMATION|windows.SYNCHRONIZE|windows.PROCESS_TERMINATE, false, pid)
	if err != nil {
		return nil
	} // never act on an inaccessible or departed process
	defer windows.CloseHandle(h)
	buf := make([]uint16, 32768)
	n := uint32(len(buf))
	if windows.QueryFullProcessImageName(h, 0, &buf[0], &n) != nil {
		return nil
	}
	path := windows.UTF16ToString(buf[:n])
	if !installedDesktop(dir, path) {
		return nil
	}
	user32.NewProc("EnumWindows").Call(closeWindow, uintptr(pid))
	result, err := windows.WaitForSingleObject(h, 3000)
	if err != nil || result == windows.WAIT_OBJECT_0 {
		return err
	}
	if result != uint32(windows.WAIT_TIMEOUT) {
		return fmt.Errorf("unexpected wait result %d", result)
	}
	if err = windows.TerminateProcess(h, 0); err != nil {
		return err
	}
	result, err = windows.WaitForSingleObject(h, 5000)
	if err != nil {
		return err
	}
	if result != windows.WAIT_OBJECT_0 {
		return fmt.Errorf("Pane is still running")
	}
	return nil
}

// Keep user-provided paths out of the command text. Disable AutoRun and delayed
// expansion, retry only the locked file and remove the directory only if empty.
func cleanupOnExit(dir string) error {
	system, err := windows.GetSystemDirectory()
	if err != nil {
		return err
	}
	cmd := exec.Command(filepath.Join(system, "cmd.exe"))
	cmd.Dir = system
	cmd.Env = append(os.Environ(), "PANE_CLEANUP_DIR="+dir)
	cmd.SysProcAttr = &syscall.SysProcAttr{CreationFlags: windows.CREATE_NO_WINDOW, CmdLine: `cmd.exe /d /v:off /c for /L %i in (1,1,30) do (del /q "%PANE_CLEANUP_DIR%\Pane-Uninstall.exe" 2>nul & if not exist "%PANE_CLEANUP_DIR%\Pane-Uninstall.exe" (rd "%PANE_CLEANUP_DIR%" & exit /b) & ping.exe -n 2 127.0.0.1 >nul)`}
	if err = cmd.Start(); err != nil {
		return err
	}
	return cmd.Process.Release()
}
