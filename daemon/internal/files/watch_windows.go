package files

import (
	"context"
	"runtime"
	"unsafe"

	"golang.org/x/sys/windows"
)

// Policy expires only on a change to the shared policy.
func (r *Registry) Policy() context.Context { return r.PolicyFor("") }

// PolicyFor expires on a share change or revocation of this device.
func (r *Registry) PolicyFor(device string) context.Context {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.policyLocked(device)
}

// OpenSearchWatch issues only a list-directory handle on a verified root,
// suitable for overlapped ReadDirectoryChangesW. Notifications are hints,
// never capabilities. The caller must close it when lifetime is canceled.
func (r *Registry) OpenSearchWatch(device, shareID string) (windows.Handle, context.Context, error) {
	v := r.begin(device)
	defer v.close()
	o, err := v.target(Path(shareID, ""), search, list, shareRW)
	if err != nil {
		return 0, nil, err
	}
	defer runtime.KeepAlive(o.node)
	// An empty relative NT name reopens the directory itself, this time
	// without FILE_SYNCHRONOUS_IO_NONALERT.
	empty, _ := windows.NewNTUnicodeString("")
	oa := windows.OBJECT_ATTRIBUTES{RootDirectory: windows.Handle(o.Fd()), ObjectName: empty, Attributes: windows.OBJ_DONT_REPARSE}
	oa.Length = uint32(unsafe.Sizeof(oa))
	var handle windows.Handle
	err = windows.NtCreateFile(&handle, list|windows.SYNCHRONIZE, &oa, &windows.IO_STATUS_BLOCK{}, nil, 0, shareRW, windows.FILE_OPEN, windows.FILE_DIRECTORY_FILE|windows.FILE_OPEN_REPARSE_POINT, 0, 0)
	if err != nil {
		return 0, nil, AccessDenied
	}
	if !v.current() {
		windows.CloseHandle(handle)
		return 0, nil, AccessDenied
	}
	return handle, o.owner.lifetime, nil
}
