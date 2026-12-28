package desktop

import (
	"errors"
	"runtime"
	"syscall"
	"unsafe"

	"golang.org/x/sys/windows"
)

var (
	createInstance         = windows.NewLazySystemDLL("ole32.dll").NewProc("CoCreateInstance")
	clsidFileOpenDialog, _ = windows.GUIDFromString("{DC1C5A9C-E88A-4DDE-A5A1-60F82A20AEF7}")
	iidFileOpenDialog, _   = windows.GUIDFromString("{D57C7288-D4AD-4768-BE02-9D969532D960}")
	errPicker              = errors.New("pickerFailed")
)

func initSTA() error {
	err := windows.CoInitializeEx(0, windows.COINIT_APARTMENTTHREADED)
	if err == syscall.Errno(1) { // S_FALSE still needs CoUninitialize.
		return nil
	}
	return err
}

type fileDialog struct{ vtbl *[30]uintptr }
type shellItem struct{ vtbl *[8]uintptr }

const (
	fosPickFolders     = 0x20
	fosForceFileSystem = 0x40
	fosPathMustExist   = 0x800
	fosDontAddToRecent = 0x02000000
	cancelled          = 0x800704c7 // HRESULT_FROM_WIN32(ERROR_CANCELLED)
)

func openDialog() (*fileDialog, error) {
	var dialog *fileDialog
	hr, _, _ := createInstance.Call(uintptr(unsafe.Pointer(&clsidFileOpenDialog)), 0, 1, uintptr(unsafe.Pointer(&iidFileOpenDialog)), uintptr(unsafe.Pointer(&dialog)))
	if int32(hr) < 0 || dialog == nil {
		return nil, errPicker
	}
	var flags uint32
	this := uintptr(unsafe.Pointer(dialog))
	hr, _, _ = syscall.SyscallN(dialog.vtbl[10], this, uintptr(unsafe.Pointer(&flags))) // GetOptions
	if int32(hr) >= 0 {
		flags |= fosPickFolders | fosForceFileSystem | fosPathMustExist | fosDontAddToRecent
		hr, _, _ = syscall.SyscallN(dialog.vtbl[9], this, uintptr(flags)) // SetOptions
	}
	if int32(hr) < 0 {
		dialog.release()
		return nil, errPicker
	}
	return dialog, nil
}

func (d *fileDialog) release() { syscall.SyscallN(d.vtbl[2], uintptr(unsafe.Pointer(d))) }
func (d *fileDialog) cancel()  { syscall.SyscallN(d.vtbl[23], uintptr(unsafe.Pointer(d)), cancelled) } // Close

// PickFolder returns an empty path and nil on user cancellation. The window
// dispatches it outside WebView2 callbacks so the Shell may run a modal loop.
func (c *Controller) PickFolder() (string, error) {
	runtime.LockOSThread()
	defer runtime.UnlockOSThread()
	if initSTA() != nil {
		return "", errPicker
	}
	defer windows.CoUninitialize()
	if c.dialog != nil {
		return "", errPicker
	}
	d, err := openDialog()
	if err != nil {
		return "", err
	}
	defer d.release()
	c.dialog = d
	defer func() { c.dialog = nil }()
	return d.show(c.owner)
}

func (d *fileDialog) show(owner uintptr) (string, error) {
	this := uintptr(unsafe.Pointer(d))
	hr, _, _ := syscall.SyscallN(d.vtbl[3], this, owner) // Show
	if uint32(hr) == cancelled {
		return "", nil
	}
	if int32(hr) < 0 {
		return "", errPicker
	}
	var item *shellItem
	hr, _, _ = syscall.SyscallN(d.vtbl[20], this, uintptr(unsafe.Pointer(&item))) // GetResult
	if int32(hr) < 0 || item == nil {
		return "", errPicker
	}
	defer syscall.SyscallN(item.vtbl[2], uintptr(unsafe.Pointer(item)))
	const sigdnFileSysPath = 0x80058000
	var path *uint16
	hr, _, _ = syscall.SyscallN(item.vtbl[5], uintptr(unsafe.Pointer(item)), sigdnFileSysPath, uintptr(unsafe.Pointer(&path)))
	if int32(hr) < 0 || path == nil {
		return "", errPicker
	}
	defer windows.CoTaskMemFree(unsafe.Pointer(path))
	return windows.UTF16PtrToString(path), nil
}
