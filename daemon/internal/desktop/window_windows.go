package desktop

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"runtime"
	"sync"
	"unsafe"

	"github.com/wailsapp/go-webview2/webviewloader"
	"golang.org/x/sys/windows"
	"pane/daemon/internal/crypto"
)

const (
	wmTray = 0x8001 + iota
	wmRestore
	wmStop
	wmReply
	wmPick
	wmCompare
)

var (
	errWindow       = errors.New("Could not open the Pane window.")
	errListener     = errors.New("A Pane listener stopped unexpectedly.")
	errRuntime      = errors.New("Cannot start Microsoft Edge WebView2. Install or repair the WebView2 Runtime and check the private data folder.")
	defWindowProc   = user32.NewProc("DefWindowProcW")
	getDPI          = user32.NewProc("GetDpiForWindow")
	copyMemory      = kernel32.NewProc("RtlMoveMemory")
	windowProc      = windows.NewCallback(dispatch)
	setupQuit, _, _ = user32.NewProc("RegisterWindowMessageW").Call(uintptr(unsafe.Pointer(wide("DogeOne.Pane.SetupQuit"))))
	windowMap       sync.Map // HWND to *window, one callback for the lifetime of the process
)

type point struct{ X, Y int32 }
type message struct {
	Window         uintptr
	ID             uint32
	WParam, LParam uintptr
	Time           uint32
	Point          point
	Private        uint32
}
type windowClass struct {
	Size, Style                        uint32
	Proc                               uintptr
	ClassExtra, WindowExtra            int32
	Instance, Icon, Cursor, Background uintptr
	Menu, Name                         *uint16
	SmallIcon                          uintptr
}

type window struct {
	c                                                  *Controller
	hwnd, icon, taskbarCreated                         uintptr
	chinese, ready, pairRequested, navigated, quitting bool
	key                                                string
	browser                                            *browserController
	view                                               *webView
	requests, hostRequests, stops, updates             chan request
	replies                                            chan reply
	pickID                                             uint32
	err                                                error
}

func chineseLocale() bool {
	lang, _, _ := kernel32.NewProc("GetUserDefaultUILanguage").Call()
	return lang&0x3ff == 4 // PRIMARYLANGID == LANG_CHINESE
}

func ShowError(err error) {
	msg := nativeErrorMessage(err, chineseLocale())
	windows.MessageBox(0, wide(msg), wide("Pane"), windows.MB_ICONERROR)
}

func nativeErrorMessage(err error, chinese bool) string {
	if !chinese {
		return err.Error()
	}
	switch err {
	case errRuntime:
		return "无法启动 Microsoft Edge WebView2。请安装或修复 WebView2 运行时，并检查专用数据目录。"
	case errStart:
		return "Pane 启动失败。请检查专用数据目录、共享目录和监听端口是否可用。"
	case errTray:
		return "无法创建 Pane 托盘图标。"
	case errWindow:
		return "无法打开 Pane 窗口。"
	case errListener:
		return "Pane 的网络监听服务意外停止。"
	case errExistingWindow:
		return "Pane 已在运行，但无法打开现有窗口。"
	case errShutdown:
		return "Pane 未能关闭所有服务。"
	default:
		return err.Error()
	}
}

// Run owns an STA and pumps both Win32 and WebView2 messages on that thread.
func Run(ctx context.Context, cfg Config) (err error) {
	if err = cfg.normalize(); err != nil {
		return err
	}
	runtime.LockOSThread()
	defer runtime.UnlockOSThread()
	user32.NewProc("SetProcessDpiAwarenessContext").Call(^uintptr(3)) // PER_MONITOR_AWARE_V2 (-4)
	appID := windows.NewLazySystemDLL("shell32.dll").NewProc("SetCurrentProcessExplicitAppUserModelID")
	if appID.Find() == nil {
		appID.Call(uintptr(unsafe.Pointer(wide("DogeOne.Pane"))))
	}
	name := className(cfg.DataDir)
	mutex, e := acquireInstance(name)
	if e == windows.ERROR_ALREADY_EXISTS {
		if cfg.StartMinimized {
			return nil
		}
		return activate(name)
	}
	if e != nil {
		return errWindow
	}
	defer windows.CloseHandle(mutex)
	if initSTA() != nil {
		return errWindow
	}
	defer windows.CoUninitialize()
	c, e := Start(cfg)
	if e != nil {
		return e
	}
	defer func() {
		if e := c.Close(); err == nil {
			err = e
		}
	}()

	// The server has verified the parent owner, protected DACL and inheritance.
	profile := filepath.Join(cfg.DataDir, "WebView2")
	if e = os.Mkdir(profile, 0700); e != nil && !os.IsExist(e) {
		return errRuntime
	}
	attr, e := windows.GetFileAttributes(wide(profile))
	if e != nil || attr&windows.FILE_ATTRIBUTE_DIRECTORY == 0 || attr&windows.FILE_ATTRIBUTE_REPARSE_POINT != 0 {
		return errRuntime
	}
	w := &window{
		c: c, chinese: chineseLocale(), key: crypto.Nonce(),
		requests: make(chan request, 32), hostRequests: make(chan request, 8),
		stops: make(chan request, 1), updates: make(chan request, 4), replies: make(chan reply, 32),
	}
	return w.run(ctx, name, profile, cfg.StartMinimized)
}

func (w *window) run(ctx context.Context, name, profile string, hidden bool) error {
	dpi, _, _ := user32.NewProc("GetDpiForSystem").Call()
	w.icon = loadIcon(int(16 * dpi / 96))
	large := loadIcon(int(32 * dpi / 96))
	destroyIcon := user32.NewProc("DestroyIcon")
	if w.icon != 0 {
		defer destroyIcon.Call(w.icon)
	}
	if large != 0 {
		defer destroyIcon.Call(large)
	}
	if w.icon == 0 || large == 0 {
		return errTray
	}
	instance, _, _ := kernel32.NewProc("GetModuleHandleW").Call(0)
	cursor, _, _ := user32.NewProc("LoadCursorW").Call(0, 32512)
	class := windowClass{Proc: windowProc, Instance: instance, Icon: large, SmallIcon: w.icon, Cursor: cursor, Background: 6, Name: wide(name)}
	class.Size = uint32(unsafe.Sizeof(class))
	atom, _, _ := user32.NewProc("RegisterClassExW").Call(uintptr(unsafe.Pointer(&class)))
	if atom == 0 {
		return errWindow
	}
	defer user32.NewProc("UnregisterClassW").Call(atom, instance)
	const cwUseDefault = 0x80000000
	const style = 0x00cf0000 | 0x02000000 // WS_OVERLAPPEDWINDOW | WS_CLIPCHILDREN
	w.hwnd, _, _ = user32.NewProc("CreateWindowExW").Call(0, atom, uintptr(unsafe.Pointer(wide("Pane"))), style,
		cwUseDefault, cwUseDefault, 1020*dpi/96, 720*dpi/96, 0, 0, instance, 0)
	if w.hwnd == 0 {
		return errWindow
	}
	w.c.owner = w.hwnd
	windowMap.Store(w.hwnd, w)
	defer windowMap.Delete(w.hwnd)
	defer user32.NewProc("DestroyWindow").Call(w.hwnd)
	w.taskbarCreated, _, _ = user32.NewProc("RegisterWindowMessageW").Call(uintptr(unsafe.Pointer(wide("TaskbarCreated"))))
	if !w.tray(nimAdd) {
		return errTray
	}
	defer w.tray(nimDelete)
	defer w.closeBrowser()
	if webviewloader.CreateCoreWebView2EnvironmentWithOptions(w, webviewloader.WithUserDataFolder(profile)) != nil {
		return errRuntime
	}
	user32.NewProc("SetTimer").Call(w.hwnd, 1, 30000, 0)
	if !hidden {
		showWindow.Call(w.hwnd, 5)
	}
	done := make(chan struct{})
	var wg sync.WaitGroup
	wg.Go(func() {
		started := w.c.started
		var failures <-chan error
		for {
			select {
			case <-done:
				return
			case <-ctx.Done():
				postMessage.Call(w.hwnd, wmStop, 0, 0)
				return
			case <-started:
				started = nil
				failures = w.c.host.Errors()
			case <-failures:
				postMessage.Call(w.hwnd, wmStop, 1, 0)
				return
			case <-w.c.compare:
				postMessage.Call(w.hwnd, wmCompare, 0, 0)
			}
		}
	})
	for _, q := range []chan request{w.requests, w.hostRequests, w.stops, w.updates} {
		wg.Go(func() { w.serveRequests(done, q) })
	}
	defer func() { close(done); w.c.cancel(); wg.Wait() }()
	get := user32.NewProc("GetMessageW")
	translate := user32.NewProc("TranslateMessage")
	send := user32.NewProc("DispatchMessageW")
	var m message
	for !w.quitting {
		r, _, _ := get.Call(uintptr(unsafe.Pointer(&m)), 0, 0, 0)
		if int32(r) < 0 {
			return errWindow
		}
		if r == 0 {
			break
		}
		translate.Call(uintptr(unsafe.Pointer(&m)))
		send.Call(uintptr(unsafe.Pointer(&m)))
	}
	return w.err
}

func (w *window) quit() {
	w.quitting = true
	if w.c.dialog != nil {
		w.c.dialog.cancel()
	}
}

func dispatch(hwnd uintptr, msg uint32, wp, lp uintptr) uintptr {
	v, ok := windowMap.Load(hwnd)
	if ok {
		w := v.(*window)
		switch msg {
		case 0x218: // WM_POWERBROADCAST
			if wp == 0x12 && w.c.running.Load() { // PBT_APMRESUMEAUTOMATIC
				w.c.host.Resume()
			}
			return 1
		case wmRestore:
			w.restore()
			return 0
		case wmCompare:
			// An active invite can be scanned while hidden in the tray.
			w.restore()
			w.pairRequested = true
			w.openPair()
			return 0
		case wmTray:
			switch lp {
			case 0x202, 0x203:
				w.restore() // WM_LBUTTONUP / WM_LBUTTONDBLCLK
			case 0x205:
				w.trayMenu()
			}
			return 0
		case wmStop:
			if wp != 0 {
				w.err = errListener
			}
			w.quit()
			return 0
		case wmReply:
			w.drainReplies()
			return 0
		case wmPick:
			if w.pickID != 0 && w.c.dialog == nil {
				id := w.pickID
				path, err := w.c.PickFolder()
				w.pickID = 0
				w.respond(answer(id, path, err))
			}
			return 0
		case 0x10: // WM_CLOSE
			showWindow.Call(hwnd, 0)
			return 0
		case 0x16: // WM_ENDSESSION
			if wp != 0 {
				w.quit()
				w.tray(nimDelete)
				_ = w.c.Close()
			}
			return 0
		case 0x113: // WM_TIMER
			if wp == 1 && !w.ready {
				w.failBrowser()
			}
			return 0
		case 0x24: // WM_GETMINMAXINFO
			dpi, _, _ := getDPI.Call(hwnd)
			minimum := point{int32(820 * dpi / 96), int32(580 * dpi / 96)}
			// MINMAXINFO.ptMinTrackSize follows three POINT fields.
			copyMemory.Call(lp+3*unsafe.Sizeof(minimum), uintptr(unsafe.Pointer(&minimum)), unsafe.Sizeof(minimum))
			return 0
		case 0x2e0: // WM_DPICHANGED, use the suggested rectangle
			var rect windows.Rect
			copyMemory.Call(uintptr(unsafe.Pointer(&rect)), lp, unsafe.Sizeof(rect))
			user32.NewProc("SetWindowPos").Call(hwnd, 0, uintptr(rect.Left), uintptr(rect.Top), uintptr(rect.Right-rect.Left), uintptr(rect.Bottom-rect.Top), 0x14)
			return 0
		case 0x07:
			w.focus() // WM_SETFOCUS
		case 0x05, 0x18:
			w.resize() // WM_SIZE, WM_SHOWWINDOW
		case 0x03:
			if w.browser != nil {
				w.browser.Vtbl.NotifyParentWindowPositionChanged.Call(uintptr(unsafe.Pointer(w.browser)))
			}
		default:
			if msg != 0 && uintptr(msg) == setupQuit {
				w.quit()
				return 0
			}
			if msg != 0 && uintptr(msg) == w.taskbarCreated && !w.tray(nimAdd) {
				w.restore()
			}
		}
	}
	result, _, _ := defWindowProc.Call(hwnd, uintptr(msg), wp, lp)
	return result
}
