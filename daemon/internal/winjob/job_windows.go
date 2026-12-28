// Package winjob launches hidden child processes inside kill-on-close jobs.
package winjob

import (
	"os/exec"
	"syscall"
	"time"
	"unsafe"

	"golang.org/x/sys/windows"
)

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

// Start takes ownership of SysProcAttr. The caller must Wait on cmd and close
// the returned handle. Failing to contain the process is a launch failure.
func Start(cmd *exec.Cmd) (windows.Handle, error) {
	job, err := windows.CreateJobObject(nil, nil)
	if err != nil {
		return 0, err
	}
	var limits windows.JOBOBJECT_EXTENDED_LIMIT_INFORMATION
	limits.BasicLimitInformation.LimitFlags = windows.JOB_OBJECT_LIMIT_KILL_ON_JOB_CLOSE
	_, err = windows.SetInformationJobObject(job, windows.JobObjectExtendedLimitInformation, uintptr(unsafe.Pointer(&limits)), uint32(unsafe.Sizeof(limits)))
	if err == nil {
		cmd.SysProcAttr = &syscall.SysProcAttr{HideWindow: true, CreationFlags: windows.CREATE_SUSPENDED | windows.CREATE_NO_WINDOW}
		err = cmd.Start()
		if err == nil {
			if err = assign(job, uint32(cmd.Process.Pid)); err == nil {
				return job, nil
			}
			_ = cmd.Process.Kill()
			_ = cmd.Wait()
		}
	}
	_ = windows.CloseHandle(job)
	return 0, err
}

// Terminate waits for descendants too. TerminateJobObject initiates exit
// asynchronously, and cmd.Wait alone only covers the root process.
func Terminate(job windows.Handle) {
	if windows.TerminateJobObject(job, 1) != nil {
		return
	}
	var info struct {
		Times                             [4]int64
		Faults, Total, Active, Terminated uint32
	}
	for {
		err := windows.QueryInformationJobObject(job, windows.JobObjectBasicAccountingInformation, uintptr(unsafe.Pointer(&info)), uint32(unsafe.Sizeof(info)), nil)
		if err != nil || info.Active == 0 {
			return
		}
		time.Sleep(time.Millisecond)
	}
}
