package desktop

import (
	"cmp"
	"net/netip"
	"slices"
	"strings"
	"unsafe"

	"golang.org/x/sys/windows"
)

type lanAdapter struct {
	row                    windows.MibIfRow2
	gateway                bool
	ipv4Metric, ipv6Metric uint32
	addresses              []netip.Addr
}

// Ethernet type alone also matches virtual switches and VPN drivers.
// Apply the same hardware and tunnel checks as netguard before ranking.
func physicalLAN(row *windows.MibIfRow2) bool {
	const hardwareInterface = 1
	if row.OperStatus != windows.IfOperStatusUp || row.InterfaceAndOperStatusFlags&hardwareInterface == 0 ||
		row.TunnelType != 0 || (row.Type != windows.IF_TYPE_ETHERNET_CSMACD && row.Type != windows.IF_TYPE_IEEE80211) {
		return false
	}
	name := strings.ToLower(windows.UTF16ToString(row.Alias[:]) + " " + windows.UTF16ToString(row.Description[:]))
	for _, marker := range []string{"virtual", "vethernet", "hyper-v", "wsl", "tun", "tap-", "clash", "vpn", "wireguard", "tailscale", "zerotier", "sing-box", "mihomo", "proxy", "windivert"} {
		if strings.Contains(name, marker) {
			return false
		}
	}
	return true
}

func lanAddresses() []string {
	const ipDadStatePreferred = 4
	size := uint32(15000)
	for size <= 4<<20 {
		data := make([]byte, size)
		first := (*windows.IpAdapterAddresses)(unsafe.Pointer(&data[0]))
		err := windows.GetAdaptersAddresses(windows.AF_UNSPEC, windows.GAA_FLAG_INCLUDE_GATEWAYS, 0, first, &size)
		if err == windows.ERROR_BUFFER_OVERFLOW {
			continue
		}
		if err != nil {
			return nil
		}
		var adapters []lanAdapter
		for adapter := first; adapter != nil; adapter = adapter.Next {
			if adapter.OperStatus != windows.IfOperStatusUp || adapter.TunnelType != 0 {
				continue
			}
			a := lanAdapter{
				row:        windows.MibIfRow2{InterfaceLuid: adapter.Luid, InterfaceIndex: adapter.IfIndex},
				gateway:    adapter.FirstGatewayAddress != nil,
				ipv4Metric: adapter.Ipv4Metric, ipv6Metric: adapter.Ipv6Metric,
			}
			if windows.GetIfEntry2Ex(windows.MibIfEntryNormalWithoutStatistics, &a.row) != nil {
				continue
			}
			for u := adapter.FirstUnicastAddress; u != nil; u = u.Next {
				ip, ok := netip.AddrFromSlice(u.Address.IP())
				if ok && u.DadState == ipDadStatePreferred {
					a.addresses = append(a.addresses, ip.Unmap())
				}
			}
			adapters = append(adapters, a)
		}
		return rankLAN(adapters)
	}
	return nil
}

// Prefer a connected physical LAN with a gateway and a low interface
// metric. This is only a QR hint. The daemon still verifies every socket.
func rankLAN(adapters []lanAdapter) []string {
	type candidate struct {
		ip       netip.Addr
		priority int
		metric   uint32
	}
	var list []candidate
	for i := range adapters {
		a := &adapters[i]
		if !physicalLAN(&a.row) {
			continue
		}
		for _, ip := range a.addresses {
			if !ip.IsPrivate() {
				continue
			}
			item := candidate{ip: ip, metric: a.ipv4Metric}
			if !a.gateway {
				item.priority += 2
			}
			if ip.Is6() {
				item.priority++
				item.metric = a.ipv6Metric
			}
			list = append(list, item)
		}
	}
	slices.SortStableFunc(list, func(a, b candidate) int {
		return cmp.Or(cmp.Compare(a.priority, b.priority), cmp.Compare(a.metric, b.metric))
	})
	var out []string
	for _, a := range list {
		out = append(out, a.ip.String())
	}
	return out
}
