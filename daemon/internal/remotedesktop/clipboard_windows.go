package remotedesktop

import (
	"errors"
	"runtime"
	"strings"
	"time"
	"unicode/utf8"
	"unsafe"

	"golang.org/x/sys/windows"
)

const maxClipboard = 64 << 10
const unicodeText = 13 // CF_UNICODETEXT

var (
	ErrClipboardEmpty = errors.New("clipboard_no_text")
	errClipboard      = errors.New("clipboard unavailable")
	kernel32          = windows.NewLazySystemDLL("kernel32.dll")
	globalAlloc       = kernel32.NewProc("GlobalAlloc")
	globalFree        = kernel32.NewProc("GlobalFree")
	globalSize        = kernel32.NewProc("GlobalSize")
	globalLock        = kernel32.NewProc("GlobalLock")
	globalUnlock      = kernel32.NewProc("GlobalUnlock")
	moveMemory        = kernel32.NewProc("RtlMoveMemory")
)

type ClipboardStore interface {
	Read() (string, error)
	// Revalidate after opening the clipboard, immediately before mutation.
	Write(text string, check func() error) error
}

type WindowsClipboard struct{}

func validClipboard(s string) bool {
	return len(s) <= maxClipboard && utf8.ValidString(s) && !strings.ContainsRune(s, 0)
}

func withClipboard(action func() error) error {
	runtime.LockOSThread()
	defer runtime.UnlockOSThread()
	// EmptyClipboard needs a real owner for SetClipboardData. Use a private
	// message-only window on the same thread, never a foreground window.
	class, _ := windows.UTF16PtrFromString("STATIC")
	hwnd, _, _ := user32.NewProc("CreateWindowExW").Call(0, uintptr(unsafe.Pointer(class)), 0, 0, 0, 0, 0, 0, ^uintptr(2), 0, 0, 0)
	if hwnd == 0 {
		return errClipboard
	}
	defer user32.NewProc("DestroyWindow").Call(hwnd)
	open := user32.NewProc("OpenClipboard")
	for attempt := 0; attempt < 6; attempt++ {
		if ok, _, _ := open.Call(hwnd); ok != 0 {
			defer user32.NewProc("CloseClipboard").Call()
			return action()
		}
		time.Sleep(10 * time.Millisecond)
	}
	return errClipboard
}

func (WindowsClipboard) Read() (string, error) {
	var text string
	err := withClipboard(func() error {
		if ok, _, _ := user32.NewProc("IsClipboardFormatAvailable").Call(unicodeText); ok == 0 {
			return ErrClipboardEmpty
		}
		h, _, _ := user32.NewProc("GetClipboardData").Call(unicodeText)
		size, _, _ := globalSize.Call(h)
		units := min(size/2, maxClipboard+1)
		if units == 0 {
			return errClipboard
		}
		p, _, _ := globalLock.Call(h)
		if p == 0 {
			return errClipboard
		}
		defer globalUnlock.Call(h)
		buf := make([]uint16, units)
		moveMemory.Call(uintptr(unsafe.Pointer(&buf[0])), p, units*2)
		for n, v := range buf {
			if v == 0 {
				text = windows.UTF16ToString(buf[:n])
				if !validClipboard(text) {
					return errClipboard
				}
				return nil
			}
		}
		return errClipboard // unterminated or oversized
	})
	if err != nil {
		return "", err
	}
	return text, nil
}

func (WindowsClipboard) Write(text string, check func() error) error {
	if !validClipboard(text) {
		return errClipboard
	}
	buf, err := windows.UTF16FromString(text)
	if err != nil {
		return err
	}
	return withClipboard(func() error {
		size := uintptr(len(buf)) * 2
		h, _, _ := globalAlloc.Call(2, size) // GMEM_MOVEABLE
		if h == 0 {
			return errClipboard
		}
		defer func() {
			if h != 0 {
				globalFree.Call(h)
			}
		}()
		p, _, _ := globalLock.Call(h)
		if p == 0 {
			return errClipboard
		}
		moveMemory.Call(p, uintptr(unsafe.Pointer(&buf[0])), size)
		globalUnlock.Call(h)
		if err := check(); err != nil {
			return err
		}
		if ok, _, _ := user32.NewProc("EmptyClipboard").Call(); ok == 0 {
			return errClipboard
		}
		if err := check(); err != nil {
			return err
		}
		if ok, _, _ := user32.NewProc("SetClipboardData").Call(unicodeText, h); ok == 0 {
			return errClipboard
		}
		h = 0 // ownership passed to Windows
		return nil
	})
}
