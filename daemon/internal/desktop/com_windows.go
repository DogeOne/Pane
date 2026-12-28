package desktop

import (
	"syscall"
	"unsafe"

	"golang.org/x/sys/windows"
)

// Only the base WebView2 COM interfaces are needed. Keep the exact native
// ABI here. The generated pkg/webview2 registers callbacks with Go string
// parameters at init, which syscall.NewCallback rejects on Windows.
type comProc uintptr

//go:uintptrescapes
func (p comProc) Call(args ...uintptr) (uintptr, uintptr, syscall.Errno) {
	return syscall.SyscallN(uintptr(p), args...)
}

type unknownVtbl struct{ QueryInterface, AddRef, Release comProc }

func (v *unknownVtbl) CallRelease(p unsafe.Pointer) { v.Release.Call(uintptr(p)) }

type environment struct {
	Vtbl *struct {
		unknownVtbl
		CreateCoreWebView2Controller comProc
	}
}
type browserController struct {
	Vtbl *struct {
		unknownVtbl
		GetIsVisible, PutIsVisible, GetBounds, PutBounds          comProc
		_                                                         [5]comProc
		MoveFocus                                                 comProc
		_                                                         [10]comProc
		NotifyParentWindowPositionChanged, Close, GetCoreWebView2 comProc
	}
}
type webView struct {
	Vtbl *struct {
		unknownVtbl
		GetSettings, GetSource, Navigate, NavigateToString, AddNavigationStarting comProc
		_                                                                         [24]comProc
		PostWebMessageAsJson, PostWebMessageAsString, AddWebMessageReceived       comProc
		_                                                                         [9]comProc
		AddNewWindowRequested                                                     comProc
	}
}
type settings struct {
	Vtbl *struct {
		unknownVtbl
		_                                 [5]comProc
		PutAreDefaultScriptDialogsEnabled comProc
		_                                 comProc
		PutIsStatusBarEnabled             comProc
		_                                 comProc
		PutAreDevToolsEnabled             comProc
		_                                 comProc
		PutAreDefaultContextMenusEnabled  comProc
		_                                 comProc
		PutAreHostObjectsAllowed          comProc
		_                                 [3]comProc
		PutIsBuiltInErrorPageEnabled      comProc
	}
}
type messageArgs struct {
	Vtbl *struct {
		unknownVtbl
		GetSource, GetWebMessageAsJson comProc
	}
}
type navigationArgs struct {
	Vtbl *struct {
		unknownVtbl
		GetUri    comProc
		_         [4]comProc
		PutCancel comProc
	}
}
type popupArgs struct {
	Vtbl *struct {
		unknownVtbl
		_          [3]comProc
		PutHandled comProc
	}
}

func (v *webView) post(data string) {
	v.Vtbl.PostWebMessageAsJson.Call(uintptr(unsafe.Pointer(v)), uintptr(unsafe.Pointer(wide(data))))
}

func (b *browserController) bounds(rect *windows.Rect) {
	// The Windows amd64 ABI passes a 16-byte RECT by reference.
	b.Vtbl.PutBounds.Call(uintptr(unsafe.Pointer(b)), uintptr(unsafe.Pointer(rect)))
}
