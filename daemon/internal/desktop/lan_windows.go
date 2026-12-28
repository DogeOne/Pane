package desktop

import (
	"cmp"
	"net/netip"
	"slices"
	"unsafe"

	"golang.org/x/sys/windows"
)

// Prefer a connected physical LAN with a gateway and a low interface
// metric. This is only a QR hint. The daemon still verifies every socket.
func lanAddresses() []string {
	type candidate struct {
		ip       netip.Addr
		priority int
		metric   uint32
	}
	var list []candidate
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
		for adapter := first; adapter != nil; adapter = adapter.Next {
			if adapter.OperStatus != windows.IfOperStatusUp || adapter.IfType != windows.IF_TYPE_ETHERNET_CSMACD && adapter.IfType != windows.IF_TYPE_IEEE80211 {
				continue
			}
			for u := adapter.FirstUnicastAddress; u != nil; u = u.Next {
				ip, ok := netip.AddrFromSlice(u.Address.IP())
				ip = ip.Unmap()
				const ipDadStatePreferred = 4
				if !ok || !ip.IsPrivate() || u.DadState != ipDadStatePreferred {
					continue
				}
				item := candidate{ip: ip, metric: adapter.Ipv4Metric}
				if adapter.FirstGatewayAddress == nil {
					item.priority += 2
				}
				if ip.Is6() {
					item.priority++
					item.metric = adapter.Ipv6Metric
				}
				list = append(list, item)
			}
		}
		break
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
