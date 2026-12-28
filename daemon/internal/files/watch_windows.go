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
	handle, err := o.watchHandle(shareRW)
	if err != nil {
		return 0, nil, err
	}
	if !v.current() {
		windows.CloseHandle(handle)
		return 0, nil, AccessDenied
	}
	return handle, o.owner.lifetime, nil
}

func (n *node) watchHandle(sharing uint32) (windows.Handle, error) {
	defer runtime.KeepAlive(n)
	// An empty relative NT name reopens the directory itself, this time
	// without FILE_SYNCHRONOUS_IO_NONALERT.
	empty, _ := windows.NewNTUnicodeString("")
	oa := windows.OBJECT_ATTRIBUTES{RootDirectory: windows.Handle(n.Fd()), ObjectName: empty, Attributes: windows.OBJ_DONT_REPARSE}
	oa.Length = uint32(unsafe.Sizeof(oa))
	var handle windows.Handle
	err := windows.NtCreateFile(&handle, list|windows.SYNCHRONIZE, &oa, &windows.IO_STATUS_BLOCK{}, nil, 0, sharing, windows.FILE_OPEN, windows.FILE_DIRECTORY_FILE|windows.FILE_OPEN_REPARSE_POINT, 0, 0)
	if err != nil {
		return 0, AccessDenied
	}
	return handle, nil
}

// Another process can add a child even while the parent denies delete
// sharing. Arm before walking and veto the rename on any completed change
// notification, including overflow. Never use a notification to grant access.
func (n *node) watchTree() (unchanged func() bool, closeWatch func(), err error) {
	h, err := n.watchHandle(shareAll)
	if err != nil {
		return nil, nil, err
	}
	var buf [256]byte
	var ov windows.Overlapped
	var pin runtime.Pinner
	pin.Pin(&buf[0])
	pin.Pin(&ov)
	const mask = windows.FILE_NOTIFY_CHANGE_FILE_NAME | windows.FILE_NOTIFY_CHANGE_DIR_NAME |
		windows.FILE_NOTIFY_CHANGE_ATTRIBUTES | windows.FILE_NOTIFY_CHANGE_SECURITY
	err = windows.ReadDirectoryChanges(h, &buf[0], uint32(len(buf)), true, mask, nil, &ov, 0)
	if err != nil && err != windows.ERROR_IO_PENDING {
		windows.CloseHandle(h)
		pin.Unpin()
		return nil, nil, AccessDenied
	}
	var size uint32
	unchanged = func() bool {
		return windows.GetOverlappedResult(h, &ov, &size, false) == windows.ERROR_IO_INCOMPLETE
	}
	closeWatch = func() {
		windows.CancelIoEx(h, &ov)
		windows.GetOverlappedResult(h, &ov, &size, true)
		windows.CloseHandle(h)
		pin.Unpin()
	}
	return unchanged, closeWatch, nil
}
