package recycle

import (
	"path/filepath"
	"runtime"
	"strings"
	"sync/atomic"
	"syscall"
	"unsafe"

	"golang.org/x/sys/windows"
	"pane/daemon/internal/files"
)

func guid(s string) windows.GUID {
	g, err := windows.GUIDFromString(s)
	if err != nil {
		panic(err)
	}
	return g
}

var (
	classFileOperation = guid("{3ad05575-8857-4850-9277-11b85bdb8e09}")
	iidFileOperation   = guid("{947aab5f-0a5c-4c13-b4d6-4bf7836fc9f8}")
	iidUnknown         = guid("{00000000-0000-0000-c000-000000000046}")
	iidSink            = guid("{04b0f1a7-9490-44bc-96e1-4296a31252e2}")
	iidShellItem       = guid("{43826d1e-e718-42ee-bc55-a1e261c37bfe}")
	createInstance     = windows.NewLazySystemDLL("ole32.dll").NewProc("CoCreateInstance")
	parseItem          = windows.NewLazySystemDLL("shell32.dll").NewProc("SHCreateItemFromParsingName")
)

const (
	eAbort                     = 0x80004004
	eNoInterface               = 0x80004002
	tsfDeleteRecycleIfPossible = 0x80
	tsfMoveAsCopyDelete        = 0x400
	fofSilent                  = 0x4
	fofNoConfirmation          = 0x10
	fofAllowUndo               = 0x40
	fofNoErrorUI               = 0x400
	fofNoConnectedElements     = 0x2000
	fofxRecycleOnDelete        = 0x80000
	fofxEarlyFailure           = 0x100000
	fofxNoCopyHooks            = 0x800000
	flags                      = fofSilent | fofNoConfirmation | fofAllowUndo | fofNoErrorUI | fofNoConnectedElements | fofxRecycleOnDelete | fofxEarlyFailure | fofxNoCopyHooks
)

type shellItem struct{ vtable *[8]uintptr }
type operation struct{ vtable *[23]uintptr }

func (i *shellItem) path() string {
	if i == nil {
		return ""
	}
	const sigdnFileSysPath = 0x80058000
	var name *uint16
	hr, _, _ := syscall.SyscallN(i.vtable[5], uintptr(unsafe.Pointer(i)), sigdnFileSysPath, uintptr(unsafe.Pointer(&name)))
	if int32(hr) < 0 || name == nil {
		return ""
	}
	defer windows.CoTaskMemFree(unsafe.Pointer(name))
	return windows.UTF16PtrToString(name)
}

// The sink object is pinned until COM releases its last reference. Callbacks
// are built once, not once per deletion (NewCallback slots are process-wide).
type sink struct {
	vtable                        *[19]uintptr
	refs                          atomic.Int32
	pin                           runtime.Pinner
	target                        *files.RecycleTarget
	probe                         probe
	allowed                       func() bool
	pre, post                     bool
	preFlags, postFlags, deleteHR uint32
	receipt                       *files.Receipt
}

func addRef(s *sink) uintptr { return uintptr(s.refs.Add(1)) }
func release(s *sink) uintptr {
	n := s.refs.Add(-1)
	if n == 0 {
		s.pin.Unpin()
	}
	return uintptr(n)
}

func queryInterface(s *sink, id *windows.GUID, out **sink) uintptr {
	if out == nil {
		return eNoInterface
	}
	*out = nil
	if id == nil || *id != iidUnknown && *id != iidSink {
		return eNoInterface
	}
	*out = s
	addRef(s)
	return 0
}

func recycling(f uint32) bool {
	return f&tsfDeleteRecycleIfPossible != 0 && f&tsfMoveAsCopyDelete == 0
}

func preDelete(s *sink, f uint32, item *shellItem) uintptr {
	s.preFlags = f
	if s.pre || !recycling(f) || item == nil || gate(s.probe, s.target) != nil || s.allowed != nil && !s.allowed() || s.target.Arm(item.path()) != nil {
		return eAbort
	}
	s.pre = true
	return 0
}

func postDelete(s *sink, f uint32, item *shellItem, hr uint32, created *shellItem) uintptr {
	s.postFlags, s.deleteHR = f, hr
	if s.post || !s.pre || !recycling(f) || item == nil || int32(hr) < 0 || created == nil {
		return eAbort
	}
	receipt, err := s.target.Confirm(created.path())
	if err != nil {
		return eAbort
	}
	s.receipt = receipt
	s.post = true
	return 0
}

// IFileOperationProgressSink in ShObjIdl_core.h order. An unexpected
// operation is never authorized by this single-item delete sink.
var (
	ok1       = windows.NewCallback(func(uintptr) uintptr { return 0 })
	ok2       = windows.NewCallback(func(uintptr, uintptr) uintptr { return 0 })
	ok3       = windows.NewCallback(func(uintptr, uintptr, uintptr) uintptr { return 0 })
	abort4    = windows.NewCallback(func(uintptr, uintptr, uintptr, uintptr) uintptr { return eAbort })
	abort5    = windows.NewCallback(func(uintptr, uintptr, uintptr, uintptr, uintptr) uintptr { return eAbort })
	abort6    = windows.NewCallback(func(uintptr, uintptr, uintptr, uintptr, uintptr, uintptr) uintptr { return eAbort })
	abort7    = windows.NewCallback(func(uintptr, uintptr, uintptr, uintptr, uintptr, uintptr, uintptr) uintptr { return eAbort })
	abort8    = windows.NewCallback(func(uintptr, uintptr, uintptr, uintptr, uintptr, uintptr, uintptr, uintptr) uintptr { return eAbort })
	sinkTable = [19]uintptr{
		windows.NewCallback(queryInterface), windows.NewCallback(addRef), windows.NewCallback(release),
		ok1, ok2, // StartOperations, FinishOperations
		abort4, abort6, // Pre/PostRenameItem
		abort5, abort7, // Pre/PostMoveItem
		abort5, abort7, // Pre/PostCopyItem
		windows.NewCallback(preDelete), windows.NewCallback(postDelete),
		abort4, abort8, // Pre/PostNewItem
		ok3, ok1, ok1, ok1, // UpdateProgress, Reset/Pause/ResumeTimer
	}
)

// Delete is the share-level entry point. The registry cannot currently
// prove live path binding, so it refuses before invoking the callback.
func Delete(reg *files.Registry, device string, target files.Target) (*files.Receipt, error) {
	var result Result
	err := reg.WithRecycleTarget(device, target, func(t *files.RecycleTarget) error {
		var err error
		result, err = Perform(t, nil)
		return err
	})
	return result.Receipt, err
}

// Result records the callbacks for reconciliation. Only a verified
// PostDeleteItem can issue a receipt.
type Result struct {
	PreFlags, PostFlags, DeleteHR uint32
	Receipt                       *files.Receipt
}

// MoveToWindowsBin accepts only a local absolute path. Admin callers with a
// share use MoveReviewedToWindowsBin to retain the original root and policy.
func MoveToWindowsBin(fullPath string) error {
	if !filepath.IsAbs(fullPath) || filepath.Clean(fullPath) != fullPath || strings.HasPrefix(fullPath, `\\`) {
		return files.InvalidPath
	}
	reg := files.NewRegistry()
	defer reg.Close()
	var root files.FileVersion
	if err := reg.AddChecked("local", filepath.Dir(fullPath), files.Permissions{Stat: true, Recycle: true}, func(version files.FileVersion) error {
		root = version
		return nil
	}); err != nil {
		return err
	}
	t := files.Path("local", filepath.Base(fullPath))
	entry, err := reg.Stat("local:review", t)
	if err != nil {
		return err
	}
	return MoveReviewedToWindowsBin(reg, t, root, entry.Version)
}

func MoveReviewedToWindowsBin(reg *files.Registry, target files.Target, root, version files.FileVersion) error {
	return reg.WithReviewedRecycleTarget(target, root, version, func(t *files.RecycleTarget) error {
		_, err := Perform(t, nil)
		return err
	})
}

// Perform requires a sealed target. An additional authorization check can
// veto an operation but can never override the system policy.
func Perform(t *files.RecycleTarget, allowed func() bool) (Result, error) {
	if t == nil || t.Path() == "" {
		return Result{}, files.RecycleUnavailable
	}
	s := &sink{target: t, probe: systemProbe{}, allowed: allowed}
	result := make(chan error, 1)
	go func() {
		runtime.LockOSThread()
		defer runtime.UnlockOSThread()
		result <- s.perform()
	}()
	err := <-result
	return Result{s.preFlags, s.postFlags, s.deleteHR, s.receipt}, err
}

func (s *sink) perform() error {
	err := windows.CoInitializeEx(0, windows.COINIT_APARTMENTTHREADED|windows.COINIT_DISABLE_OLE1DDE)
	if err != nil && err != syscall.Errno(1) {
		return files.RecycleUnavailable
	} // S_FALSE also requires uninitialization.
	defer windows.CoUninitialize()
	return withReservation(s.probe, s.target, s.submit)
}
func (s *sink) submit() error {
	if s.allowed != nil && !s.allowed() {
		return files.RecycleUnavailable
	}
	if err := s.target.Protect(); err != nil {
		return err
	}
	s.vtable = &sinkTable
	s.pin.Pin(s)
	addRef(s)
	defer release(s)
	var op *operation
	const inprocServer = 1
	hr, _, _ := createInstance.Call(uintptr(unsafe.Pointer(&classFileOperation)), 0, inprocServer, uintptr(unsafe.Pointer(&iidFileOperation)), uintptr(unsafe.Pointer(&op)))
	if int32(hr) < 0 || op == nil {
		return files.RecycleUnavailable
	}
	defer syscall.SyscallN(op.vtable[2], uintptr(unsafe.Pointer(op)))
	// SetOperationFlags.
	hr, _, _ = syscall.SyscallN(op.vtable[5], uintptr(unsafe.Pointer(op)), flags)
	if int32(hr) < 0 {
		return files.RecycleUnavailable
	}
	path, err := windows.UTF16PtrFromString(s.target.Path())
	if err != nil {
		return files.RecycleUnavailable
	}
	var item *shellItem
	hr, _, _ = parseItem.Call(uintptr(unsafe.Pointer(path)), 0, uintptr(unsafe.Pointer(&iidShellItem)), uintptr(unsafe.Pointer(&item)))
	if int32(hr) < 0 || item == nil {
		return files.RecycleUnavailable
	}
	defer syscall.SyscallN(item.vtable[2], uintptr(unsafe.Pointer(item)))
	// DeleteItem queues only this item and its per-item progress sink.
	hr, _, _ = syscall.SyscallN(op.vtable[18], uintptr(unsafe.Pointer(op)), uintptr(unsafe.Pointer(item)), uintptr(unsafe.Pointer(s)))
	if int32(hr) < 0 {
		return files.RecycleUnavailable
	}
	performed, _, _ := syscall.SyscallN(op.vtable[21], uintptr(unsafe.Pointer(op)))
	var aborted int32
	hr, _, _ = syscall.SyscallN(op.vtable[22], uintptr(unsafe.Pointer(op)), uintptr(unsafe.Pointer(&aborted)))
	if int32(performed) < 0 || int32(hr) < 0 || aborted != 0 || !s.pre || !s.post || s.receipt == nil {
		return files.RecycleUnavailable
	}
	return nil
}

func Restore(reg *files.Registry, device string, dest files.Target, receipt *files.Receipt) error {
	return reg.Restore(device, dest, receipt)
}
