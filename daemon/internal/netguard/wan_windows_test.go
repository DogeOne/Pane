package netguard

import (
	"net/netip"
	"slices"
	"strings"
	"testing"

	"golang.org/x/sys/windows"
)

func wanAdapter(name string, ips ...string) LANAdapter {
	var a LANAdapter
	a.Row.InterfaceAndOperStatusFlags = 1
	a.Row.Type = windows.IF_TYPE_ETHERNET_CSMACD
	a.Row.OperStatus = windows.IfOperStatusUp
	copy(a.Row.Alias[:], windows.StringToUTF16(name))
	for _, ip := range ips {
		a.Addresses = append(a.Addresses, netip.MustParseAddr(ip))
	}
	return a
}

func TestDetectRemoteEndpoints(t *testing.T) {
	hardware := wanAdapter("Ethernet", "240e::6", "240e::1", "240e::1", "240e::5", "240e::2", "240e::3", "240e::4", "fc00::2", "fe80::1", "::1", "::", "ff02::1", "192.168.0.1")
	down := wanAdapter("Tailscale", "100.64.9.8")
	down.Row.OperStatus = windows.IfOperStatusDown
	loop := wanAdapter("WireGuard", "10.4.5.6")
	loop.Row.Type = windows.IF_TYPE_SOFTWARE_LOOPBACK
	wg := wanAdapter("tun", "10.1.2.3")
	copy(wg.Row.Description[:], windows.StringToUTF16("WireGuard Tunnel"))
	adapters := []LANAdapter{hardware, down, loop, wg,
		wanAdapter("Tailscale", "100.64.1.5", "fd7a:115c:a1e0::42", "fe80::1", "::1"),
		wanAdapter("Ethernet 2", "100.127.255.254", "fd7a:115c:a1e0::2"),
		wanAdapter("zeroTier", "10.4.2.3"), wanAdapter("Work VPN", "240e::7")}
	got := remoteEndpoints(adapters, 44771, false, "[240e:0::1]:44771")
	want := []RemoteEndpoint{{"[240e:0::1]:44771", IPv6, 44771, "Custom"}}
	for _, n := range []string{"2", "3", "4", "5"} {
		want = append(want, RemoteEndpoint{"[240e::" + n + "]:44771", IPv6, 44771, "IPv6"})
	}
	if !slices.Equal(got, want) {
		t.Fatalf("global or deduplication: %+v", got)
	}
	slices.Reverse(adapters)
	got = remoteEndpoints(adapters, 44771, true, "[240e:0::1]:44771")
	want = append(want,
		RemoteEndpoint{"10.1.2.3:44771", Overlay, 44771, "WireGuard"},
		RemoteEndpoint{"10.4.2.3:44771", Overlay, 44771, "ZeroTier"},
		RemoteEndpoint{"100.127.255.254:44771", Overlay, 44771, "Overlay"},
		RemoteEndpoint{"100.64.1.5:44771", Overlay, 44771, "Tailscale"},
		RemoteEndpoint{"[fd7a:115c:a1e0::2]:44771", Overlay, 44771, "Overlay"},
		RemoteEndpoint{"[fd7a:115c:a1e0::42]:44771", Overlay, 44771, "Tailscale"})
	if !slices.Equal(got, want) {
		t.Fatalf("overlay: %+v", got)
	}
	for addr, mode := range map[string]string{
		"my.example.net:3000": IPv4, "100.63.255.255:80": IPv4, "100.64.0.1:80": Overlay, "100.128.0.1:80": IPv4,
		"[fd7a:115c:a1e0::1]:80": Overlay, "[240e::1]:80": IPv6,
	} {
		if got := remoteEndpoints(nil, 44771, true, addr); !slices.Equal(got, []RemoteEndpoint{{addr, mode, 44771, "Custom"}}) {
			t.Error("custom", got)
		}
	}
}

func TestInboundWANMode(t *testing.T) {
	ethernet := wanAdapter("Ethernet")
	down, virtual, tunnel, loop := ethernet, ethernet, ethernet, ethernet
	down.Row.OperStatus = windows.IfOperStatusDown
	virtual.Row.InterfaceAndOperStatusFlags = 0
	tunnel.Row.Type = windows.IF_TYPE_TUNNEL
	loop.Row.Type = windows.IF_TYPE_SOFTWARE_LOOPBACK
	for _, tc := range []struct {
		adapter          LANAdapter
		local, remote    string
		allowMesh, onLAN bool
		want             string
	}{
		{ethernet, "192.168.0.10", "203.0.113.2", false, false, IPv4},
		{ethernet, "192.168.0.10", "192.168.0.5", true, true, ""},
		{ethernet, "240e::1", "2001:db8::2", false, false, IPv6},
		{ethernet, "fd00::1", "2001:db8::2", true, false, ""},
		{ethernet, "240e::1", "192.0.2.1", false, false, ""},
		{ethernet, "240e::1", "fe80::2", false, false, ""},
		{ethernet, "127.0.0.2", "192.0.2.1", true, false, ""},
		{ethernet, "100.64.2.2", "100.64.2.1", false, false, ""},
		{ethernet, "100.64.2.2", "100.64.2.1", true, true, Overlay},
		{wanAdapter("Tailscale"), "fd7a:115c:a1e0::2", "fd7a:115c:a1e0::1", true, true, Overlay},
		{tunnel, "10.1.0.1", "10.1.0.2", false, true, ""},
		{tunnel, "10.1.0.1", "10.1.0.2", true, true, Overlay},
		{virtual, "192.168.0.10", "203.0.113.2", false, false, ""},
		{down, "100.64.0.1", "100.64.0.2", true, false, ""},
		{loop, "100.64.0.1", "100.64.0.2", true, false, ""},
	} {
		got := wanMode(&tc.adapter.Row, netip.MustParseAddr(tc.local), netip.MustParseAddr(tc.remote), tc.allowMesh, tc.onLAN)
		if got != tc.want {
			t.Errorf("%s -> %s = %q, want %q", tc.local, tc.remote, got, tc.want)
		}
	}
}

func TestFirewallRuleDetection(t *testing.T) {
	const exe = `C:\Pane\paned.exe`
	const rule = "v2.30|Action=Allow|Active=TRUE|Dir=In|Protocol=6|"
	for fields, want := range map[string]bool{
		"LPort=44771|": true, "LPort=447710|": false, "RPort=44771|": false, "LPort=44772|LPort=44771|": true,
		"App=" + exe + "|": true, "App=" + exe + "|LPort=44772|": false, "App=other.exe|LPort=44771|": false,
		"Name=44771|": false, "LPort=44771|Svc=other|": false,
	} {
		if allowsTCP(rule+fields, 44771, exe) != want {
			t.Error(fields)
		}
	}
	for old, repl := range map[string]string{"Allow": "Block", "TRUE": "FALSE", "Dir=In": "Dir=Out", "Protocol=6": "Protocol=17"} {
		if allowsTCP(strings.ReplaceAll(rule, old, repl)+"LPort=44771|", 44771, exe) {
			t.Error(repl)
		}
	}
	info := CheckFirewallPort(44771)
	if info.Port != 44771 || info.SuggestedCommand != "New-NetFirewallRule -DisplayName 'Pane Direct TCP 44771' -Direction Inbound -Protocol TCP -LocalPort 44771 -Action Allow" || info.Allowed && !info.Checked {
		t.Fatal(info)
	}
}
