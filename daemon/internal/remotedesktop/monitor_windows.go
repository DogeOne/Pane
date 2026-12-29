package remotedesktop

import (
	"fmt"
	"strings"
	"syscall"
	"unsafe"

	"golang.org/x/sys/windows"
	"pane/daemon/internal/crypto"
)

type Monitor struct {
	DisplayID string `json:"displayId,omitempty"`
	Index     int    `json:"index"`
	Name      string `json:"name"`
	Width     int    `json:"width"`
	Height    int    `json:"height"`
	X         int    `json:"x"`
	Y         int    `json:"y"`
	Primary   bool   `json:"primary"`

	// FFmpeg addresses outputs on adapter 0 independently of the wire index.
	hasDXGI bool
	dxgiIdx int
}

var (
	user32              = windows.NewLazySystemDLL("user32.dll")
	enumDisplayMonitors = user32.NewProc("EnumDisplayMonitors")
	getMonitorInfo      = user32.NewProc("GetMonitorInfoW")
	enumDisplaySettings = user32.NewProc("EnumDisplaySettingsW")
	monitorCallback     = windows.NewCallback(collectMonitor)
	createDXGIFactory1  = windows.NewLazySystemDLL("dxgi.dll").NewProc("CreateDXGIFactory1")
	iidDXGIFactory1     = windows.GUID{Data1: 0x770aae78, Data2: 0xf26f, Data3: 0x4dba, Data4: [8]byte{0xa8, 0x29, 0x25, 0x3c, 0x83, 0xd1, 0xb3, 0x87}}
)

// EnumDisplayMonitors is synchronous. Use a single permanent callback, with
// a per-invocation result passed as LPARAM, even on concurrent probes.
func EnumerateMonitors() []Monitor {
	out := []Monitor{}
	ok, _, _ := enumDisplayMonitors.Call(0, 0, monitorCallback, uintptr(unsafe.Pointer(&out)))
	if ok == 0 {
		return []Monitor{}
	}
	matchDXGIOutputs(out, dxgiAdapter0Outputs())
	return displaySnapshot(out)
}

// Keep identifiers independent of enumeration order, but include the virtual
// coordinate system used to map input. Never modify a provider's shared slice.
func displaySnapshot(monitors []Monitor) []Monitor {
	out := append([]Monitor{}, monitors...)
	if len(out) == 0 {
		return out
	}
	b := virtualBounds(out)
	for i, m := range out {
		id := fmt.Sprintf("%q:%d:%d:%d:%d:%t:%d:%d:%d:%d", m.Name, m.X, m.Y, m.Width, m.Height, m.Primary, b.X, b.Y, b.Width, b.Height)
		out[i].DisplayID = crypto.SHA256([]byte(id))[:32]
	}
	return out
}

func matchDXGIOutputs(monitors []Monitor, outputs []string) {
	for i := range monitors {
		for idx, name := range outputs {
			if name != "" && strings.EqualFold(name, monitors[i].Name) {
				monitors[i].hasDXGI = true
				monitors[i].dxgiIdx = idx
				break
			}
		}
	}
}

// Vtable prefixes from dxgi.h. All slots have the native pointer width.
type dxgiObjectVtbl struct {
	_       [2]uintptr // IUnknown::QueryInterface, AddRef
	release uintptr    // IUnknown::Release (2)
	_       [4]uintptr // IDXGIObject
}

type dxgiFactory1 struct {
	vtbl *struct {
		dxgiObjectVtbl
		_             [5]uintptr // IDXGIFactory
		enumAdapters1 uintptr    // IDXGIFactory1 (12)
	}
}

type dxgiAdapter1 struct {
	vtbl *struct {
		dxgiObjectVtbl
		enumOutputs uintptr // inherited from IDXGIAdapter (7)
	}
}

type dxgiOutput struct {
	vtbl *struct {
		dxgiObjectVtbl
		getDesc uintptr // IDXGIOutput (7)
	}
}

type dxgiOutputDesc struct {
	DeviceName         [32]uint16
	DesktopCoordinates [4]int32
	AttachedToDesktop  int32
	Rotation           uint32
	Monitor            uintptr
}

// Keep an entry for every EnumOutputs index, including detached outputs or
// failed descriptors. Compacting the list would shift subsequent indices.
func dxgiAdapter0Outputs() []string {
	if createDXGIFactory1.Find() != nil {
		return nil
	}
	var factory *dxgiFactory1
	hr, _, _ := createDXGIFactory1.Call(uintptr(unsafe.Pointer(&iidDXGIFactory1)), uintptr(unsafe.Pointer(&factory)))
	if int32(hr) < 0 || factory == nil {
		return nil
	}
	defer syscall.SyscallN(factory.vtbl.release, uintptr(unsafe.Pointer(factory)))

	var adapter *dxgiAdapter1
	hr, _, _ = syscall.SyscallN(factory.vtbl.enumAdapters1, uintptr(unsafe.Pointer(factory)), 0, uintptr(unsafe.Pointer(&adapter)))
	if int32(hr) < 0 || adapter == nil {
		return nil
	}
	defer syscall.SyscallN(adapter.vtbl.release, uintptr(unsafe.Pointer(adapter)))

	var names []string
	for i := uintptr(0); ; i++ {
		var output *dxgiOutput
		hr, _, _ = syscall.SyscallN(adapter.vtbl.enumOutputs, uintptr(unsafe.Pointer(adapter)), i, uintptr(unsafe.Pointer(&output)))
		if uint32(hr) == uint32(windows.DXGI_ERROR_NOT_FOUND) {
			return names
		}
		if int32(hr) < 0 || output == nil {
			return nil
		}
		var desc dxgiOutputDesc
		hr, _, _ = syscall.SyscallN(output.vtbl.getDesc, uintptr(unsafe.Pointer(output)), uintptr(unsafe.Pointer(&desc)))
		syscall.SyscallN(output.vtbl.release, uintptr(unsafe.Pointer(output)))
		var name string
		if int32(hr) >= 0 && desc.AttachedToDesktop != 0 {
			name = windows.UTF16ToString(desc.DeviceName[:])
		}
		names = append(names, name)
	}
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
