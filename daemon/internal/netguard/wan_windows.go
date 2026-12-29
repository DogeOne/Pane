package netguard

import (
	"net"
	"net/netip"
	"slices"
	"strings"

	"golang.org/x/sys/windows"
	"pane/daemon/internal/store"
)

type RemoteEndpoint struct {
	Address string `json:"address"`
	Mode    string `json:"mode"`
	Port    uint16 `json:"port"`
	Label   string `json:"label"`
}

var (
	carrierNAT   = netip.MustParsePrefix("100.64.0.0/10")
	tailscaleULA = netip.MustParsePrefix("fd7a:115c:a1e0::/48")
)

func meshIP(ip netip.Addr) bool {
	return carrierNAT.Contains(ip) || tailscaleULA.Contains(ip)
}

func meshLabel(row *windows.MibIfRow2) string {
	name := strings.ToLower(windows.UTF16ToString(row.Alias[:]) + " " + windows.UTF16ToString(row.Description[:]))
	for _, label := range []string{"Tailscale", "WireGuard", "ZeroTier", "Overlay"} {
		if strings.Contains(name, strings.ToLower(label)) {
			return label
		}
	}
	return ""
}

func globalIPv6(ip netip.Addr) bool {
	return ip.Is6() && ip.As16()[0]&0xe0 == 0x20 && ip.Zone() == ""
}

// A STUN mapping never establishes consent to use an overlay.
func PublicIPv4(ip netip.Addr) bool {
	return ip.Is4() && ip.IsGlobalUnicast() && !ip.IsPrivate() && !carrierNAT.Contains(ip) && ip.As4()[0] > 0 && ip.As4()[0] < 224
}

// Match the phone's authority and explicit mode checks. A single invalid
// entry would cause it to discard the entire signed announcement.
func ValidRemoteEndpoint(address, mode string) bool {
	if address == "" || !store.ValidWANEndpoint(address) {
		return false
	}
	ap, err := netip.ParseAddrPort(address)
	if err != nil {
		host, _, _ := net.SplitHostPort(address)
		label := strings.ToLower(host[strings.LastIndexByte(host, '.')+1:])
		return (mode == IPv4 || mode == IPv6) && label != "local" && label != "localhost" && strings.ContainsAny(label, "abcdefghijklmnopqrstuvwxyz")
	}
	ip := ap.Addr()
	if ip.Is6() && strings.Contains(address, ".") {
		return false
	}
	switch mode {
	case IPv4:
		return PublicIPv4(ip)
	case IPv6:
		return globalIPv6(ip)
	case Overlay:
		return !ip.Is4In6() && (meshIP(ip) || ip.IsPrivate())
	}
	return false
}

func overlayAdapter(row *windows.MibIfRow2) bool {
	alias, desc := windows.UTF16ToString(row.Alias[:]), windows.UTF16ToString(row.Description[:])
	return meshLabel(row) != "" || adapterIsVirtual(alias, desc, row.Type, row.TunnelType)
}

// A custom authority can use a translated port. Classify its literal IP
// against all local adapters before filtering automatic addresses by bind.
func customOverlay(adapters []LANAdapter, ip netip.Addr) bool {
	if meshIP(ip) {
		return true
	}
	for i := range adapters {
		a := &adapters[i]
		if a.Row.OperStatus != windows.IfOperStatusUp || a.Row.Type == windows.IF_TYPE_SOFTWARE_LOOPBACK {
			continue
		}
		for _, addr := range a.Addresses {
			if addr.Unmap() == ip && overlayAdapter(&a.Row) {
				return true
			}
		}
	}
	return false
}

// DetectRemoteEndpoints uses local interface data only. custom is the
// validated external authority and may specify a translated port.
func DetectRemoteEndpoints(port uint16, allowOverlay bool, custom string) []RemoteEndpoint {
	endpoints, _ := DetectRemoteEndpointsForListener(netip.AddrPortFrom(netip.IPv6Unspecified(), port), allowOverlay, custom)
	return endpoints
}

// DetectRemoteEndpointsForListener returns both the endpoint list and the
// custom authority safe to advertise from the same interface snapshot.
func DetectRemoteEndpointsForListener(bind netip.AddrPort, allowOverlay bool, custom string) ([]RemoteEndpoint, string) {
	return remoteEndpoints(activeAdapters(true), bind, allowOverlay, custom)
}

func remoteEndpoints(adapters []LANAdapter, bind netip.AddrPort, allowOverlay bool, custom string) ([]RemoteEndpoint, string) {
	boundIP, port := bind.Addr().Unmap(), bind.Port()
	out := []RemoteEndpoint{}
	seen := make(map[string]bool)
	if custom != "" {
		mode, key := IPv4, strings.ToLower(custom)
		if ap, err := netip.ParseAddrPort(custom); err == nil {
			ip := ap.Addr().Unmap()
			key = netip.AddrPortFrom(ip, ap.Port()).String()
			if customOverlay(adapters, ip) {
				mode = Overlay
			} else if ip.Is6() {
				mode = IPv6
			}
		}
		if mode == Overlay && !allowOverlay || !ValidRemoteEndpoint(custom, mode) {
			custom = ""
		} else {
			out = append(out, RemoteEndpoint{custom, mode, port, "Custom"})
		}
		seen[key] = true
	}

	var global, mesh []RemoteEndpoint
	for i := range adapters {
		a := &adapters[i]
		if a.Row.OperStatus != windows.IfOperStatusUp || a.Row.Type == windows.IF_TYPE_SOFTWARE_LOOPBACK {
			continue
		}
		label, hardware := meshLabel(&a.Row), physicalLAN(&a.Row)
		for _, addr := range a.Addresses {
			ip := addr.Unmap()
			if !ip.IsGlobalUnicast() || ip.Zone() != "" || (!boundIP.IsUnspecified() && ip != boundIP) {
				continue
			}
			address := netip.AddrPortFrom(ip, port).String()
			if seen[address] {
				continue
			}
			switch {
			case label != "" || meshIP(ip):
				if !allowOverlay || !ValidRemoteEndpoint(address, Overlay) {
					continue
				}
				source := label
				if source == "" {
					source = "Overlay"
				}
				mesh = append(mesh, RemoteEndpoint{address, Overlay, port, source})
			case hardware && globalIPv6(ip):
				global = append(global, RemoteEndpoint{address, IPv6, port, "IPv6"})
			default:
				continue
			}
			seen[address] = true
		}
	}
	byAddress := func(a, b RemoteEndpoint) int { return strings.Compare(a.Address, b.Address) }
	slices.SortFunc(global, byAddress)
	slices.SortFunc(mesh, byAddress)
	out = append(out, global[:min(4, len(global))]...)
	return append(out, mesh...), custom
}

// InspectWAN checks the selected return route against the interface owning
// the accepted socket. Unrelated outbound VPNs and proxy settings do not
// establish or invalidate this evidence.
func InspectWAN(local, remote netip.Addr, allowOverlay bool) string {
	index, ok := bestInterface(remote)
	if !ok {
		return ""
	}
	iface, err := net.InterfaceByIndex(int(index))
	if err != nil || iface.Flags&net.FlagUp == 0 || iface.Flags&net.FlagLoopback != 0 {
		return ""
	}
	row := windows.MibIfRow2{InterfaceIndex: index}
	if windows.GetIfEntry2Ex(windows.MibIfEntryNormalWithoutStatistics, &row) != nil || row.InterfaceIndex != index {
		return ""
	}
	addrs, err := iface.Addrs()
	if err != nil {
		return ""
	}
	for _, addr := range addrs {
		prefix, err := netip.ParsePrefix(addr.String())
		if err != nil || prefix.Addr().Unmap() != local {
			continue
		}
		verified, onLink := inspectRoute(index, local, remote)
		if !verified {
			return ""
		}
		return wanMode(&row, local, remote, allowOverlay, onLink || prefix.Contains(remote))
	}
	return ""
}

func wanMode(row *windows.MibIfRow2, local, remote netip.Addr, allowOverlay, localNetwork bool) string {
	if row.OperStatus != windows.IfOperStatusUp || row.Type == windows.IF_TYPE_SOFTWARE_LOOPBACK ||
		!local.IsGlobalUnicast() || !remote.IsGlobalUnicast() || local == remote ||
		local.Is4() != remote.Is4() || local.Zone() != "" || remote.Zone() != "" {
		return ""
	}
	if meshIP(local) || overlayAdapter(row) {
		if allowOverlay {
			return Overlay
		}
		return ""
	}
	// A failed LAN tuple or permission check must never fall back to WAN
	// on the same physical subnet, even when remote access is enabled.
	if localNetwork || !physicalLAN(row) {
		return ""
	}
	if local.Is4() {
		return IPv4
	}
	if globalIPv6(local) {
		return IPv6
	}
	return ""
}
