package remotedesktop

import (
	"reflect"
	"testing"

	"golang.org/x/sys/windows"
	"pane/daemon/internal/lifecycle"
)

func TestMonitorMetadata(t *testing.T) {
	// Read-only enumeration, with no capture or clipboard calls.
	monitors := EnumerateMonitors()
	if monitors == nil || len(monitors) == 0 && lifecycle.Probe().DesktopOperable {
		t.Fatal("missing displays")
	}
	for i, m := range monitors {
		if m.Index != i || m.Name == "" || m.Width <= 0 || m.Height <= 0 {
			t.Fatal(m)
		}
	}
	for _, proc := range []*windows.LazyProc{sendInput, globalAlloc, globalFree, globalSize, globalLock, globalUnlock, moveMemory} {
		if err := proc.Find(); err != nil {
			t.Fatal(err)
		}
	}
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
