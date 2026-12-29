package desktop

import (
	_ "embed"
	"encoding/binary"
	"errors"
	"strings"
	"time"
	"unsafe"

	"golang.org/x/sys/windows"
	"pane/daemon/internal/crypto"
)

//go:embed pane.ico
var iconData []byte

var (
	user32            = windows.NewLazySystemDLL("user32.dll")
	kernel32          = windows.NewLazySystemDLL("kernel32.dll")
	notifyIcon        = windows.NewLazySystemDLL("shell32.dll").NewProc("Shell_NotifyIconW")
	postMessage       = user32.NewProc("PostMessageW")
	showWindow        = user32.NewProc("ShowWindow")
	foreground        = user32.NewProc("SetForegroundWindow")
	errTray           = errors.New("Could not create the Pane notification icon.")
	errExistingWindow = &ActivationError{}
)

type ActivationError struct{}

func (*ActivationError) Error() string {
	return "Pane is already running but its window is unavailable."
}

func wide(s string) *uint16 { p, _ := windows.UTF16PtrFromString(s); return p }

func className(dir string) string {
	return "PaneDesktopSingleInstance-" + crypto.SHA256([]byte(strings.ToLower(dir)))
}

func acquireInstance(name string) (windows.Handle, error) {
	h, err := windows.CreateMutex(nil, false, wide(`Local\`+name))
	if err != nil && h != 0 {
		windows.CloseHandle(h)
		h = 0
	}
	return h, err
}

func activate(name string) error {
	// The first launch may still be opening the ledgers and probing tools.
	find := user32.NewProc("FindWindowW")
	visible := user32.NewProc("IsWindowVisible")
	iconic := user32.NewProc("IsIconic")
	return retryActivation(time.Now().Add(12*time.Second), func() bool {
		hwnd, _, _ := find.Call(uintptr(unsafe.Pointer(wide(name))), 0)
		if hwnd == 0 {
			return false
		}
		var pid uint32
		if _, err := windows.GetWindowThreadProcessId(windows.HWND(hwnd), &pid); err != nil {
			return false
		}
		user32.NewProc("AllowSetForegroundWindow").Call(uintptr(pid))
		posted, _, _ := postMessage.Call(hwnd, wmRestore, 0, 0)
		if posted == 0 {
			return false
		}
		// ShowWindow returns previous visibility. Observe the actual state
		// and re-find the class in case the target was destroyed mid-post.
		shown, _, _ := visible.Call(hwnd)
		minimized, _, _ := iconic.Call(hwnd)
		current, _, _ := find.Call(uintptr(unsafe.Pointer(wide(name))), 0)
		return shown != 0 && minimized == 0 && current == hwnd
	})
}

func retryActivation(deadline time.Time, try func() bool) error {
	for time.Now().Before(deadline) {
		if try() {
			return nil
		}
		time.Sleep(min(100*time.Millisecond, time.Until(deadline)))
	}
	return errExistingWindow
}

// NOTIFYICONDATAW, current version. Keep the default callback protocol
// (uID in wParam and mouse message in lParam).
type notifyData struct {
	Size                uint32
	Window              uintptr
	ID, Flags, Callback uint32
	Icon                uintptr
	Tip                 [128]uint16
	State, StateMask    uint32
	Info                [256]uint16
	Version             uint32
	InfoTitle           [64]uint16
	InfoFlags           uint32
	GUID                windows.GUID
	BalloonIcon         uintptr
}

const (
	nimAdd     = 0
	nimModify  = 1
	nimDelete  = 2
	nifMessage = 1
	nifIcon    = 2
	nifTip     = 4
)

func loadIcon(size int) uintptr {
	// Choose the first PNG at least as large as the requested DPI size.
	images := int(binary.LittleEndian.Uint16(iconData[4:]))
	for i := range images {
		entry := iconData[6+i*16:]
		w := int(entry[0])
		if w == 0 {
			w = 256
		}
		if w < size && i+1 < images {
			continue
		}
		length := binary.LittleEndian.Uint32(entry[8:])
		offset := binary.LittleEndian.Uint32(entry[12:])
		h, _, _ := user32.NewProc("CreateIconFromResourceEx").Call(uintptr(unsafe.Pointer(&iconData[offset])), uintptr(length), 1, 0x30000, uintptr(size), uintptr(size), 0)
		return h
	}
	return 0
}

func (w *window) tray(op uintptr) bool {
	data := notifyData{Window: w.hwnd, ID: 1, Flags: nifMessage | nifIcon | nifTip, Callback: wmTray, Icon: w.icon}
	data.Size = uint32(unsafe.Sizeof(data))
	tip := "Pane · Host running"
	if w.chinese {
		tip = "Pane · 服务运行中"
	}
	if !w.c.running.Load() {
		tip = "Pane · Startup blocked"
		if w.chinese {
			tip = "Pane · 启动受阻"
		}
	}
	copy(data.Tip[:], windows.StringToUTF16(tip))
	ok, _, _ := notifyIcon.Call(op, uintptr(unsafe.Pointer(&data)))
	return ok != 0
}

func (w *window) restore() {
	showWindow.Call(w.hwnd, 9) // SW_RESTORE
	foreground.Call(w.hwnd)
	w.focus()
}

func (w *window) trayMenu() {
	labels := [...]string{"Open Pane", "Pair a Phone", "Quit Pane"}
	if w.chinese {
		labels = [...]string{"打开 Pane 面板", "配对新手机", "退出 Pane"}
	}
	menu, _, _ := user32.NewProc("CreatePopupMenu").Call()
	if menu == 0 {
		return
	}
	defer user32.NewProc("DestroyMenu").Call(menu)
	appendItem := user32.NewProc("AppendMenuW")
	for i, label := range labels {
		if i == 1 && !w.c.running.Load() {
			continue
		}
		if i == 2 {
			if w.c.running.Load() && w.c.host.RemoteControlActive() {
				stop := "Stop remote control"
				if w.chinese {
					stop = "停止远程控制"
				}
				appendItem.Call(menu, 0, 4, uintptr(unsafe.Pointer(wide(stop))))
			}
			appendItem.Call(menu, 0x800, 0, 0)
		}
		appendItem.Call(menu, 0, uintptr(i+1), uintptr(unsafe.Pointer(wide(label))))
	}
	var p point
	user32.NewProc("GetCursorPos").Call(uintptr(unsafe.Pointer(&p)))
	foreground.Call(w.hwnd)
	// TPM_RETURNCMD | TPM_RIGHTBUTTON | TPM_NONOTIFY
	id, _, _ := user32.NewProc("TrackPopupMenu").Call(menu, 0x182, uintptr(p.X), uintptr(p.Y), 0, w.hwnd, 0)
	postMessage.Call(w.hwnd, 0, 0, 0)
	switch id {
	case 1:
		w.restore()
	case 2:
		w.restore()
		w.pairRequested = true
		w.openPair()
	case 3:
		w.quit()
	case 4:
		w.c.host.StopRemoteControl()
	}
}
