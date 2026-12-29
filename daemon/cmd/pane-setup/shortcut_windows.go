package main

import (
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"syscall"
	"unsafe"

	"golang.org/x/sys/windows"
)

var (
	ole           = windows.NewLazySystemDLL("ole32.dll")
	clsidLink, _  = windows.GUIDFromString("{00021401-0000-0000-C000-000000000046}")
	iidLink, _    = windows.GUIDFromString("{000214F9-0000-0000-C000-000000000046}")
	iidPersist, _ = windows.GUIDFromString("{0000010B-0000-0000-C000-000000000046}")
	iidStore, _   = windows.GUIDFromString("{886D8EEB-8CF2-4446-8D02-CDBA1DBDCF99}")
	appModel, _   = windows.GUIDFromString("{9F4C2855-9F79-4B39-A8D0-E1D42DE1D5F3}")
)

func wide(s string) *uint16 { p, _ := windows.UTF16PtrFromString(s); return p }

func inSTA(f func() error) error {
	runtime.LockOSThread()
	defer runtime.UnlockOSThread()
	err := windows.CoInitializeEx(0, windows.COINIT_APARTMENTTHREADED)
	if err != nil && err != syscall.Errno(1) {
		return err
	} // S_FALSE also needs balancing
	defer windows.CoUninitialize()
	return f()
}

type object struct{ vtbl *[30]uintptr }

type propertyKey struct {
	fmtid windows.GUID
	pid   uint32
}

type stringVariant struct {
	vt       uint16
	reserved [3]uint16
	str      *uint16
	extra    uintptr
}

var appIDKey = propertyKey{appModel, 5} // PKEY_AppUserModel_ID

func hresult(hr uintptr) error {
	if int32(hr) < 0 {
		return syscall.Errno(uint32(hr))
	}
	return nil
}

func createObject(class, iid *windows.GUID) (*object, error) {
	var obj *object
	hr, _, _ := ole.NewProc("CoCreateInstance").Call(uintptr(unsafe.Pointer(class)), 0, 1, uintptr(unsafe.Pointer(iid)), uintptr(unsafe.Pointer(&obj)))
	return obj, hresult(hr)
}

//go:uintptrescapes
func (o *object) call(index int, args ...uintptr) error {
	hr, _, _ := syscall.SyscallN(o.vtbl[index], append([]uintptr{uintptr(unsafe.Pointer(o))}, args...)...)
	return hresult(hr)
}

func (o *object) release() { o.call(2) }
func (o *object) query(iid *windows.GUID) (*object, error) {
	var out *object
	err := o.call(0, uintptr(unsafe.Pointer(iid)), uintptr(unsafe.Pointer(&out)))
	return out, err
}

func (link *object) setAppID(id string) error {
	store, err := link.query(&iidStore)
	if err != nil {
		return err
	}
	defer store.release()
	value := stringVariant{vt: 31, str: wide(id)} // VT_LPWSTR
	if err = store.call(6, uintptr(unsafe.Pointer(&appIDKey)), uintptr(unsafe.Pointer(&value))); err != nil {
		return err
	}
	return store.call(7) // Commit
}

type shortcut struct{ target, args, description, icon string }

// Shortcut helpers run on the caller's STA.
func (s shortcut) save(path string) error {
	link, err := createObject(&clsidLink, &iidLink)
	if err != nil {
		return err
	}
	defer link.release()
	for _, prop := range []struct {
		index int
		value string
	}{
		{20, s.target},              // SetPath
		{11, s.args},                // SetArguments
		{9, filepath.Dir(s.target)}, // SetWorkingDirectory
		{7, s.description},          // SetDescription
	} {
		if err = link.call(prop.index, uintptr(unsafe.Pointer(wide(prop.value)))); err != nil {
			return err
		}
	}
	if err = link.call(17, uintptr(unsafe.Pointer(wide(s.icon))), 0); err != nil {
		return err
	} // SetIconLocation
	id := appID
	if filepath.Base(s.target) == uninstaller {
		id += ".Uninstall"
	}
	if err = link.setAppID(id); err != nil {
		return err
	}
	persist, err := link.query(&iidPersist)
	if err != nil {
		return err
	}
	defer persist.release()
	return persist.call(6, uintptr(unsafe.Pointer(wide(path))), 1) // IPersistFile::Save
}

func readShortcut(path string) (shortcut, error) {
	var result shortcut
	link, err := createObject(&clsidLink, &iidLink)
	if err != nil {
		return result, err
	}
	defer link.release()
	persist, err := link.query(&iidPersist)
	if err != nil {
		return result, err
	}
	defer persist.release()
	if err = persist.call(5, uintptr(unsafe.Pointer(wide(path))), 0); err != nil {
		return result, err
	} // Load
	buf := make([]uint16, 32768)
	if err = link.call(3, uintptr(unsafe.Pointer(&buf[0])), uintptr(len(buf)), 0, 0); err != nil {
		return result, err
	} // GetPath without interactive resolution
	result.target = windows.UTF16ToString(buf)
	var index int32
	if err = link.call(16, uintptr(unsafe.Pointer(&buf[0])), uintptr(len(buf)), uintptr(unsafe.Pointer(&index))); err != nil {
		return result, err
	}
	result.icon = windows.UTF16ToString(buf)
	if err = link.call(10, uintptr(unsafe.Pointer(&buf[0])), uintptr(len(buf))); err != nil {
		return result, err
	}
	result.args = windows.UTF16ToString(buf)
	return result, nil
}

func (s *setup) shortcuts(dir string, desktop, menu, remove bool) error {
	if !desktop && !menu {
		return nil
	}
	return inSTA(func() error {
		app := filepath.Join(dir, "Pane.exe")
		start := filepath.Join(s.programs, "Pane")
		handle := func(path, target, args, desc string) error {
			if info, err := os.Lstat(path); err == nil {
				if !info.Mode().IsRegular() {
					return nil
				}
				old, err := readShortcut(path)
				if err != nil || !directChild(dir, old.target) {
					return nil
				} // never replace or remove another user's link
				if remove {
					return os.Remove(path)
				}
			} else if !os.IsNotExist(err) {
				return err
			}
			if remove {
				return nil
			}
			return (shortcut{target, args, desc, target}).save(path)
		}
		if desktop {
			if err := handle(filepath.Join(s.desktop, "Pane.lnk"), app, "", "Pane"); err != nil {
				return err
			}
		}
		if menu {
			if !remove {
				if err := os.MkdirAll(start, 0755); err != nil {
					return err
				}
			}
			if err := handle(filepath.Join(start, "Pane.lnk"), app, "", "Pane"); err != nil {
				return err
			}
			if err := handle(filepath.Join(start, "Uninstall Pane.lnk"), filepath.Join(dir, uninstaller), "--uninstall", "Uninstall Pane"); err != nil {
				return err
			}
			if remove {
				return removeEmpty(start)
			}
		}
		return nil
	})
}

func browse(owner uintptr) (string, error) {
	class, _ := windows.GUIDFromString("{DC1C5A9C-E88A-4DDE-A5A1-60F82A20AEF7}")
	iid, _ := windows.GUIDFromString("{D57C7288-D4AD-4768-BE02-9D969532D960}")
	dialog, err := createObject(&class, &iid)
	if err != nil {
		return "", err
	}
	defer dialog.release()
	var options uint32
	if err = dialog.call(10, uintptr(unsafe.Pointer(&options))); err != nil {
		return "", err
	}
	// FOS_PICKFOLDERS | FORCEFILESYSTEM | PATHMUSTEXIST | DONTADDTORECENT
	if err = dialog.call(9, uintptr(options)|0x20|0x40|0x800|0x02000000); err != nil {
		return "", err
	}
	if err = dialog.call(3, owner); err == syscall.Errno(0x800704c7) {
		return "", nil
	} else if err != nil {
		return "", err
	}
	var item *object
	if err = dialog.call(20, uintptr(unsafe.Pointer(&item))); err != nil {
		return "", err
	}
	defer item.release()
	var path *uint16
	if err = item.call(5, 0x80058000, uintptr(unsafe.Pointer(&path))); err != nil {
		return "", err
	}
	if path == nil {
		return "", fmt.Errorf("no folder selected")
	}
	defer windows.CoTaskMemFree(unsafe.Pointer(path))
	return windows.UTF16PtrToString(path), nil
}
