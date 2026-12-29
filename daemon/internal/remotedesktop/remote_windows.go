// Package remotedesktop manages opt-in native sessions and Sunshine discovery.
package remotedesktop

import (
	"context"
	"net"
	"os"
	"os/exec"
	"strconv"
	"strings"
	"time"

	"pane/daemon/internal/netguard"
)

type RemoteInfo struct {
	SunshineInstalled  bool      `json:"sunshineInstalled"`
	SunshineRunning    bool      `json:"sunshineRunning"`
	SunshinePort       int       `json:"sunshinePort"`
	HostAddress        string    `json:"hostAddress"`
	MoonlightURI       string    `json:"moonlightUri"`
	NativeSupported    bool      `json:"nativeSupported"`
	HoldLeaseSupported bool      `json:"holdLeaseSupported,omitempty"`
	NativeEnabled      bool      `json:"nativeEnabled"`
	DesktopOperable    bool      `json:"desktopOperable"`
	AllowInput         bool      `json:"allowInput"`
	AllowClipboard     bool      `json:"allowClipboard"`
	AllowAudio         bool      `json:"allowAudio,omitempty,omitzero"`
	AudioSupported     bool      `json:"audioSupported,omitempty,omitzero"`
	ActiveSession      bool      `json:"activeSession"`
	Monitors           []Monitor `json:"monitors"`
}

// ProbeRemote never starts a service, opens a URL or sends application data.
func ProbeRemote(ctx context.Context) RemoteInfo {
	_, err := exec.LookPath("sunshine.exe")
	installed := err == nil
	if !installed {
		f, err := os.Stat(`C:\Program Files\Sunshine\sunshine.exe`)
		installed = err == nil && f.Mode().IsRegular()
	}
	return remoteInfo(installed, netguard.LANAddresses(), func(port int) bool {
		dial := net.Dialer{Timeout: 100 * time.Millisecond}
		conn, err := dial.DialContext(ctx, "tcp4", "127.0.0.1:"+strconv.Itoa(port))
		if err != nil {
			return false
		}
		_ = conn.Close()
		return true
	})
}

func remoteInfo(installed bool, hosts []string, listens func(int) bool) RemoteInfo {
	r := RemoteInfo{SunshineInstalled: installed, SunshinePort: 47984, Monitors: []Monitor{}}
	for _, port := range []int{47984, 47989} {
		if listens(port) {
			r.SunshineRunning = true
			r.SunshinePort = port
			break
		}
	}
	if len(hosts) > 0 {
		host := hosts[0]
		r.HostAddress = host
		if strings.Contains(host, ":") {
			host = "[" + host + "]"
		}
		r.MoonlightURI = "moonlight://" + host
	}
	return r
}
