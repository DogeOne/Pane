package lifecycle

import (
	"unsafe"

	"golang.org/x/sys/windows"
)

var (
	user32           = windows.NewLazySystemDLL("user32.dll")
	systemMetrics    = user32.NewProc("GetSystemMetrics")
	openInputDesktop = user32.NewProc("OpenInputDesktop")
	getObjectInfo    = user32.NewProc("GetUserObjectInformationW")
	closeDesktop     = user32.NewProc("CloseDesktop")
	powerStatus      = windows.NewLazySystemDLL("kernel32.dll").NewProc("GetSystemPowerStatus")
	querySession     = windows.NewLazySystemDLL("wtsapi32.dll").NewProc("WTSQuerySessionInformationW")
)

type Diagnostic struct {
	PCOnline            string `json:"pcOnline"`
	DesktopOperable     bool   `json:"desktopOperable"`
	Monitors            int    `json:"monitors"`
	Session             string `json:"session"`
	DefaultInputDesktop bool   `json:"defaultInputDesktop"`
	PowerSource         string `json:"powerSource"`
}

// Probe describes the running process's session. An available interactive
// desktop is a prerequisite for capture, never proof that remote input works.
func Probe() Diagnostic {
	const smCMonitors = 80
	count, _, _ := systemMetrics.Call(smCMonitors)
	return diagnostic(int(count), sessionState(), defaultDesktop(), powerSource())
}

func diagnostic(monitors int, session string, input bool, source string) Diagnostic {
	return Diagnostic{
		PCOnline: "daemon_running", DesktopOperable: monitors > 0 && session == "active" && input,
		Monitors: monitors, Session: session, DefaultInputDesktop: input, PowerSource: source,
	}
}

func sessionState() string {
	const (
		currentSession = 0xffffffff
		connectState   = 8 // WTSConnectState
	)
	var state *uint32
	var size uint32
	ok, _, _ := querySession.Call(0, currentSession, connectState,
		uintptr(unsafe.Pointer(&state)), uintptr(unsafe.Pointer(&size)))
	if ok == 0 || state == nil {
		return "unknown"
	}
	defer windows.WTSFreeMemory(uintptr(unsafe.Pointer(state)))
	if size != 4 {
		return "unknown"
	}
	switch *state {
	case windows.WTSActive:
		return "active"
	case windows.WTSDisconnected:
		return "disconnected"
	default:
		return "inactive"
	}
}

// WTSActive can include a locked session. Require read-only access to the
// default input desktop as well. Never switch desktops or expose a name.
func defaultDesktop() bool {
	const desktopReadObjects = 1
	h, _, _ := openInputDesktop.Call(0, 0, desktopReadObjects)
	if h == 0 {
		return false
	}
	defer closeDesktop.Call(h)
	const uoiName = 2
	var name [64]uint16
	var needed uint32
	ok, _, _ := getObjectInfo.Call(h, uoiName, uintptr(unsafe.Pointer(&name[0])),
		unsafe.Sizeof(name), uintptr(unsafe.Pointer(&needed)))
	return ok != 0 && windows.UTF16ToString(name[:]) == "Default"
}

func powerSource() string {
	var status struct {
		ac, batteryFlags, percent, systemFlags byte
		lifeTime, fullLifeTime                 uint32
	}
	ok, _, _ := powerStatus.Call(uintptr(unsafe.Pointer(&status)))
	if ok != 0 {
		switch status.ac {
		case 0:
			return "battery"
		case 1:
			return "ac"
		}
	}
	return "unknown"
}
