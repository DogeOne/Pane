package remotedesktop

import (
	"encoding/json/v2"
	"reflect"
	"strings"
	"testing"
	"unsafe"

	"golang.org/x/sys/windows"
	"pane/daemon/internal/lifecycle"
)

func TestMonitorMetadata(t *testing.T) {
	// Read-only enumeration, with no capture or clipboard calls.
	var desc dxgiOutputDesc
	if unsafe.Offsetof(desc.Monitor) != 88 || unsafe.Sizeof(desc) != 88+unsafe.Sizeof(uintptr(0)) {
		t.Fatal("unexpected DXGI_OUTPUT_DESC layout")
	}
	outputs := dxgiAdapter0Outputs()
	monitors := EnumerateMonitors()
	if monitors == nil || len(monitors) == 0 && lifecycle.Probe().DesktopOperable {
		t.Fatal("missing displays")
	}
	matched := 0
	for i, m := range monitors {
		if m.Index != i || m.Name == "" || m.Width <= 0 || m.Height <= 0 {
			t.Fatal(m)
		}
		if m.hasDXGI {
			matched++
			if m.dxgiIdx < 0 || m.dxgiIdx >= len(outputs) || !strings.EqualFold(m.Name, outputs[m.dxgiIdx]) {
				t.Fatalf("monitor %+v does not match adapter 0 outputs %v", m, outputs)
			}
		}
		checkMonitorJSON(t, m)
	}
	t.Logf("%d monitors, %d adapter 0 outputs, %d matches", len(monitors), len(outputs), matched)
	for _, proc := range []*windows.LazyProc{sendInput, globalAlloc, globalFree, globalSize, globalLock, globalUnlock, moveMemory} {
		if err := proc.Find(); err != nil {
			t.Fatal(err)
		}
	}
}

func checkMonitorJSON(t *testing.T, m Monitor) {
	t.Helper()
	raw, err := json.Marshal(m)
	if err != nil {
		t.Fatal(err)
	}
	var fields map[string]any
	if err := json.Unmarshal(raw, &fields); err != nil || len(fields) != 8 || len(m.DisplayID) != 32 || fields["displayId"] != m.DisplayID {
		t.Fatalf("unexpected monitor JSON %s: %v", raw, err)
	}
	for _, name := range []string{"index", "name", "width", "height", "x", "y", "primary"} {
		if _, ok := fields[name]; !ok {
			t.Fatalf("missing %s in %s", name, raw)
		}
	}
}

func TestMatchDXGIOutputs(t *testing.T) {
	monitors := []Monitor{{Index: 0, Name: "DISPLAY1"}, {Index: 1, Name: "DISPLAY2"}, {Index: 2, Name: "DISPLAY3"}}
	matchDXGIOutputs(monitors, []string{"display2", "", "DISPLAY1"})
	if !monitors[0].hasDXGI || monitors[0].dxgiIdx != 2 || !monitors[1].hasDXGI || monitors[1].dxgiIdx != 0 || monitors[2].hasDXGI {
		t.Fatal(monitors)
	}
	checkMonitorJSON(t, displaySnapshot(monitors)[0])
}

func TestRemoteInfo(t *testing.T) {
	for _, tc := range []struct {
		name      string
		installed bool
		hosts     []string
		listens   func(int) bool
		want      RemoteInfo
	}{
		{"absent", false, nil, func(int) bool { return false },
			RemoteInfo{SunshinePort: 47984}},
		{"installed but stopped", true, nil, func(int) bool { return false },
			RemoteInfo{SunshineInstalled: true, SunshinePort: 47984}},
		{"IPv4 fallback port", true, []string{"192.168.1.5", "192.168.1.6"}, func(port int) bool { return port == 47989 },
			RemoteInfo{SunshineInstalled: true, SunshineRunning: true, SunshinePort: 47989,
				HostAddress: "192.168.1.5", MoonlightURI: "moonlight://192.168.1.5"}},
		{"IPv6 preferred port", true, []string{"fd00::42"}, func(int) bool { return true },
			RemoteInfo{SunshineInstalled: true, SunshineRunning: true, SunshinePort: 47984,
				HostAddress: "fd00::42", MoonlightURI: "moonlight://[fd00::42]"}},
		{"running outside install paths", false, nil, func(port int) bool { return port == 47984 },
			RemoteInfo{SunshineRunning: true, SunshinePort: 47984}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			tc.want.Monitors = []Monitor{}
			if got := remoteInfo(tc.installed, tc.hosts, tc.listens); !reflect.DeepEqual(got, tc.want) {
				t.Fatalf("got %+v, want %+v", got, tc.want)
			}
		})
	}
}
