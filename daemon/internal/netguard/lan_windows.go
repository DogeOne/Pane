package netguard

import (
	"cmp"
	"net/netip"
	"slices"
	"strings"
	"unsafe"

	"golang.org/x/sys/windows"
)

type LANAdapter struct {
	Row                    windows.MibIfRow2
	Gateway                bool
	IPv4Metric, IPv6Metric uint32
	Addresses              []netip.Addr
}

// Ethernet type alone also matches virtual switches and VPN drivers.
func physicalLAN(row *windows.MibIfRow2) bool {
	if !adapterIsHardwareLAN(row.InterfaceAndOperStatusFlags, row.OperStatus, row.Type) {
		return false
	}
	alias, desc := windows.UTF16ToString(row.Alias[:]), windows.UTF16ToString(row.Description[:])
	if adapterIsVirtual(alias, desc, row.Type, row.TunnelType) {
		return false
	}
	name := strings.ToLower(alias + " " + desc)
	for _, marker := range []string{"virtual", "vethernet", "hyper-v", "wsl"} {
		if strings.Contains(name, marker) {
			return false
		}
	}
	return true
}

func LANAddresses() []string {
	return RankLAN(activeAdapters(false))
}

// LANHints is local display data only. Inspect global IPv6 separately from
// the stable, listener-scoped addresses safe to advertise to a peer.
func LANHints(port uint16) ([]string, bool) {
	return lanHints(activeAdapters(false), port)
}

func lanHints(adapters []LANAdapter, port uint16) (addresses []string, global bool) {
	seen := make(map[netip.Addr]bool)
	for i := range adapters {
		a := &adapters[i]
		if !physicalLAN(&a.Row) || meshLabel(&a.Row) != "" {
			continue
		}
		for _, ip := range a.Addresses {
			ip = ip.Unmap()
			global = global || globalIPv6(ip)
			if ip.IsPrivate() && !meshIP(ip) && !seen[ip] {
				seen[ip] = true
				addresses = append(addresses, netip.AddrPortFrom(ip, port).String())
			}
		}
	}
	return addresses, global
}

// LANAdapters retains interface identity for callers that must scope each
// multicast membership and its advertised addresses to the same link.
func LANAdapters() []LANAdapter {
	return activeAdapters(false)
}

// MulticastAddresses excludes overlay ranges even on a hardware interface.
func (a *LANAdapter) MulticastAddresses() []netip.Addr {
	if !physicalLAN(&a.Row) || meshLabel(&a.Row) != "" {
		return nil
	}
	var ips []netip.Addr
	for _, ip := range a.Addresses {
		ip = ip.Unmap()
		if !meshIP(ip) && (ip.IsPrivate() || ip.IsLinkLocalUnicast()) {
			ips = append(ips, ip)
		}
	}
	return ips
}

func activeAdapters(forRemote bool) []LANAdapter {
	const ipAdapterAddressTransient = 2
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
		var adapters []LANAdapter
		for adapter := first; adapter != nil; adapter = adapter.Next {
			if adapter.OperStatus != windows.IfOperStatusUp || !forRemote && adapter.TunnelType != 0 {
				continue
			}
			a := LANAdapter{
				Row:        windows.MibIfRow2{InterfaceLuid: adapter.Luid, InterfaceIndex: adapter.IfIndex},
				Gateway:    adapter.FirstGatewayAddress != nil,
				IPv4Metric: adapter.Ipv4Metric, IPv6Metric: adapter.Ipv6Metric,
			}
			if windows.GetIfEntry2Ex(windows.MibIfEntryNormalWithoutStatistics, &a.Row) != nil {
				continue
			}
			for u := adapter.FirstUnicastAddress; u != nil; u = u.Next {
				ip, ok := netip.AddrFromSlice(u.Address.IP())
				if !ok || u.DadState != windows.IpDadStatePreferred {
					continue
				}
				// Do not teach phones temporary IPv6 privacy addresses.
				if forRemote && u.Flags&ipAdapterAddressTransient != 0 && globalIPv6(ip) {
					continue
				}
				a.Addresses = append(a.Addresses, ip.Unmap())
			}
			adapters = append(adapters, a)
		}
		return adapters
	}
	return nil
}

// Prefer a connected physical LAN with a gateway and a low interface
// metric. This is a display hint. The daemon still verifies every socket.
func RankLAN(adapters []LANAdapter) []string {
	type candidate struct {
		ip       netip.Addr
		priority int
		metric   uint32
	}
	var list []candidate
	for i := range adapters {
		a := &adapters[i]
		if !physicalLAN(&a.Row) {
			continue
		}
		for _, ip := range a.Addresses {
			if !ip.IsPrivate() {
				continue
			}
			item := candidate{ip: ip, metric: a.IPv4Metric}
			if !a.Gateway {
				item.priority += 2
			}
			if ip.Is6() {
				item.priority++
				item.metric = a.IPv6Metric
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
