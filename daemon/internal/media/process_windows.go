package media

import (
	"context"
	"errors"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"syscall"
	"unsafe"

	"golang.org/x/sys/windows"
)

var ErrTool = errors.New("media tool failed")
var ErrLimit = errors.New("media response too large")

// Start suspended so the child cannot consume input or spawn descendants
// before the job owns it. os/exec closes the primary thread handle on Start.
func resume(pid uint32) error {
	snapshot, err := windows.CreateToolhelp32Snapshot(windows.TH32CS_SNAPTHREAD, 0)
	if err != nil {
		return err
	}
	defer windows.CloseHandle(snapshot)
	var entry windows.ThreadEntry32
	entry.Size = uint32(unsafe.Sizeof(entry))
	for err = windows.Thread32First(snapshot, &entry); err == nil; err = windows.Thread32Next(snapshot, &entry) {
		if entry.OwnerProcessID != pid {
			continue
		}
		thread, err := windows.OpenThread(windows.THREAD_SUSPEND_RESUME, false, entry.ThreadID)
		if err != nil {
			return err
		}
		defer windows.CloseHandle(thread)
		_, err = windows.ResumeThread(thread)
		return err
	}
	return err
}

func assign(job windows.Handle, pid uint32) error {
	process, err := windows.OpenProcess(windows.PROCESS_SET_QUOTA|windows.PROCESS_TERMINATE, false, pid)
	if err != nil {
		return err
	}
	defer windows.CloseHandle(process)
	if err := windows.AssignProcessToJobObject(job, process); err != nil {
		return err
	}
	return resume(pid)
}

type output func(io.Reader) error

// Never return stderr, the authenticated input URL or a local path to a peer.
// All callbacks must stop on ctx cancellation, including under backpressure.
func (e *Engine) run(ctx context.Context, program string, args []string, consume output) error {
	if err := context.Cause(ctx); err != nil {
		return err
	}
	job, err := windows.CreateJobObject(nil, nil)
	if err != nil {
		return ErrTool
	}
	defer windows.CloseHandle(job)
	var limits windows.JOBOBJECT_EXTENDED_LIMIT_INFORMATION
	limits.BasicLimitInformation.LimitFlags = windows.JOB_OBJECT_LIMIT_KILL_ON_JOB_CLOSE
	if _, err = windows.SetInformationJobObject(job, windows.JobObjectExtendedLimitInformation, uintptr(unsafe.Pointer(&limits)), uint32(unsafe.Sizeof(limits))); err != nil {
		return ErrTool
	}

	executable := program
	if e.config.FFmpegDir != "" {
		executable = filepath.Join(e.config.FFmpegDir, program+".exe")
	}
	cmd := exec.Command(executable, args...)
	cmd.SysProcAttr = &syscall.SysProcAttr{HideWindow: true, CreationFlags: windows.CREATE_SUSPENDED | windows.CREATE_NO_WINDOW}
	for _, kv := range os.Environ() {
		key, _, _ := strings.Cut(kv, "=")
		switch strings.ToUpper(key) {
		case "HTTP_PROXY", "HTTPS_PROXY", "ALL_PROXY", "FFREPORT", "NO_PROXY":
			continue
		}
		cmd.Env = append(cmd.Env, kv)
	}
	cmd.Env = append(cmd.Env, "NO_PROXY=127.0.0.1")
	stdout, err := cmd.StdoutPipe()
	if err != nil {
		return ErrTool
	}
	defer stdout.Close()
	if cmd.Start() != nil {
		return ErrTool
	}
	pid := uint32(cmd.Process.Pid)
	if assign(job, pid) != nil {
		_ = cmd.Process.Kill()
		_ = cmd.Wait()
		return ErrTool
	}
	killed := make(chan struct{})
	stop := context.AfterFunc(ctx, func() {
		_ = windows.TerminateJobObject(job, 1)
		_ = cmd.Process.Kill()
		close(killed)
	})
	if e.observeProcess != nil {
		e.observeProcess(program, pid)
	}
	err = consume(stdout)
	if err != nil {
		_ = windows.TerminateJobObject(job, 1)
		_ = cmd.Process.Kill()
	}
	wait := cmd.Wait()
	if !stop() {
		<-killed
	}
	if cause := context.Cause(ctx); cause != nil {
		return cause
	}
	if err != nil {
		return err
	}
	if wait != nil {
		return ErrTool
	}
	return nil
}

func collect(dst *[]byte, maxBytes int64) output {
	return func(r io.Reader) error {
		data, err := io.ReadAll(io.LimitReader(r, maxBytes+1))
		if err != nil {
			return ErrTool
		}
		if int64(len(data)) > maxBytes {
			return ErrLimit
		}
		*dst = data
		return nil
	}
}
