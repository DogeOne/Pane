package desktop

import (
	"net/netip"
	"slices"
	"testing"

	"golang.org/x/sys/windows"
	"pane/daemon/internal/netguard"
)

func testAdapter(alias, description, ip string, metric uint32) netguard.LANAdapter {
	a := netguard.LANAdapter{
		Row: windows.MibIfRow2{
			Type: windows.IF_TYPE_ETHERNET_CSMACD, OperStatus: windows.IfOperStatusUp,
			InterfaceAndOperStatusFlags: 1,
		},
		Gateway: true, IPv4Metric: metric, IPv6Metric: metric,
		Addresses: []netip.Addr{netip.MustParseAddr(ip)},
	}
	copy(a.Row.Alias[:], windows.StringToUTF16(alias))
	copy(a.Row.Description[:], windows.StringToUTF16(description))
	return a
}

func TestRankLANExcludesVirtualAdapters(t *testing.T) {
	wifi := testAdapter("Wi-Fi", "Wireless", "192.168.8.106", 45)
	wifi.Row.Type = windows.IF_TYPE_IEEE80211
	ethernet := testAdapter("Ethernet", "Gigabit LAN", "10.3.1.2", 20)
	nonHardware := testAdapter("Ethernet 2", "Ethernet", "10.8.0.2", 1)
	nonHardware.Row.InterfaceAndOperStatusFlags = 2
	tunnel := testAdapter("Ethernet 3", "Ethernet", "10.9.0.2", 2)
	tunnel.Row.TunnelType = 1
	virtual := []netguard.LANAdapter{
		nonHardware, tunnel,
		testAdapter("Work VPN", "Ethernet", "10.10.0.1", 1),
		testAdapter("Ethernet 4", "TAP-Windows Adapter V9", "10.11.0.1", 1),
		testAdapter("Ethernet 5", "Wintun Userspace Tunnel", "10.12.0.1", 1),
		testAdapter("vEthernet (WSL)", "Hyper-V Virtual Ethernet Adapter", "172.25.144.1", 1),
	}
	if got := netguard.RankLAN(virtual); len(got) != 0 || suggest(":44772", 44772, got) != "" {
		t.Fatalf("virtual-only host advertised %v", got)
	}
	for _, physical := range []netguard.LANAdapter{wifi, ethernet} {
		got := netguard.RankLAN(append(virtual, physical))
		want := physical.Addresses[0].String()
		if !slices.Equal(got, []string{want}) || suggest(":44772", 44772, got) != want+":44772" {
			t.Fatalf("low-metric virtual gateway displaced %s: %v", want, got)
		}
	}
}

func TestRankLANPrefersPrivateGatewayAndMetric(t *testing.T) {
	first := testAdapter("Ethernet", "Gigabit LAN", "192.168.1.8", 15)
	first.Addresses = append(first.Addresses, netip.MustParseAddr("fd00::2"), netip.MustParseAddr("169.254.1.2"),
		netip.MustParseAddr("127.0.0.1"), netip.MustParseAddr("8.8.8.8"))
	second := testAdapter("Ethernet 2", "LAN", "192.168.2.1", 45)
	local := testAdapter("Ethernet 3", "LAN", "10.0.0.5", 1)
	local.Gateway = false
	down := testAdapter("Ethernet 4", "LAN", "10.1.0.2", 1)
	down.Row.OperStatus = windows.IfOperStatusDown
	ppp := testAdapter("Dial-up", "Modem", "10.2.0.2", 1)
	ppp.Row.Type = windows.IF_TYPE_PPP
	got := netguard.RankLAN([]netguard.LANAdapter{local, second, ppp, down, first})
	want := []string{"192.168.1.8", "192.168.2.1", "fd00::2", "10.0.0.5"}
	if !slices.Equal(got, want) {
		t.Fatalf("addresses = %v, want %v", got, want)
	}
	for _, tc := range []struct{ bind, want string }{
		{"", "192.168.1.8:44772"}, {"[fd00::2]:0", "[fd00::2]:44772"}, {"127.0.0.1:0", "127.0.0.1:44772"},
		{"8.8.8.8:0", ""}, {"172.25.144.1:44772", ""},
	} {
		if hint := suggest(tc.bind, 44772, got); hint != tc.want {
			t.Errorf("bind %q suggested %q, want %q", tc.bind, hint, tc.want)
		}
	}
}
