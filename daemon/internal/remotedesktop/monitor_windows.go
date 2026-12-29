package remotedesktop

import (
	"unsafe"

	"golang.org/x/sys/windows"
)

type Monitor struct {
	Index   int    `json:"index"`
	Name    string `json:"name"`
	Width   int    `json:"width"`
	Height  int    `json:"height"`
	X       int    `json:"x"`
	Y       int    `json:"y"`
	Primary bool   `json:"primary"`
}

var (
	user32              = windows.NewLazySystemDLL("user32.dll")
	enumDisplayMonitors = user32.NewProc("EnumDisplayMonitors")
	getMonitorInfo      = user32.NewProc("GetMonitorInfoW")
	enumDisplaySettings = user32.NewProc("EnumDisplaySettingsW")
	monitorCallback     = windows.NewCallback(collectMonitor)
)

// EnumDisplayMonitors is synchronous. Use a single permanent callback, with
// a per-invocation result passed as LPARAM, even on concurrent probes.
func EnumerateMonitors() []Monitor {
	out := []Monitor{}
	ok, _, _ := enumDisplayMonitors.Call(0, 0, monitorCallback, uintptr(unsafe.Pointer(&out)))
	if ok == 0 {
		return []Monitor{}
	}
	return out
}

func collectMonitor(h, _, _ uintptr, result *[]Monitor) uintptr {
	var info struct {
		Size          uint32
		Monitor, Work [4]int32
		Flags         uint32
		Device        [32]uint16
	}
	info.Size = uint32(unsafe.Sizeof(info))
	if ok, _, _ := getMonitorInfo.Call(h, uintptr(unsafe.Pointer(&info))); ok == 0 {
		return 0
	}
	// DEVMODEW's display union starts at byte 76. Unlike rcMonitor, this
	// query always supplies the current physical pixels, independent of DPI.
	var mode struct {
		Device                      [32]uint16
		Spec, Driver, Size, Extra   uint16
		Fields                      uint32
		X, Y                        int32
		Orientation, FixedOutput    uint32
		Printer                     [5]uint16
		Form                        [32]uint16
		LogPixels                   uint16
		BitsPerPixel, Width, Height uint32
		Tail                        [10]uint32
	}
	mode.Size = uint16(unsafe.Sizeof(mode))
	if ok, _, _ := enumDisplaySettings.Call(uintptr(unsafe.Pointer(&info.Device[0])), 0xffffffff, uintptr(unsafe.Pointer(&mode))); ok == 0 || mode.Width == 0 || mode.Height == 0 {
		return 0
	}
	*result = append(*result, Monitor{Index: len(*result), Name: windows.UTF16ToString(info.Device[:]), Primary: info.Flags&1 != 0,
		Width: int(mode.Width), Height: int(mode.Height), X: int(mode.X), Y: int(mode.Y)})
	return 1
}
