package netguard

import (
	"errors"
	"net"
	"net/netip"
	"os"
	"strings"
	"unsafe"

	"golang.org/x/sys/windows"
	"golang.org/x/sys/windows/registry"
)

// WindowsProbe only reads local state. A clean WFP snapshot alone does
// not prove a particular socket was never redirected. Require independent
// flow evidence too, e.g. from an audited per-flow policy integration.
type WindowsProbe struct {
	Unredirected func(local, target netip.Addr) bool
	// InboundLAN applies inbound same-subnet TCP listener semantics: outbound
	// HTTP client proxy settings (WinINET/WinHTTP/HTTP_PROXY/NO_PROXY) cannot
	// intercept an inbound TCP listener. Active TUN/Wintun/VPN adapters,
	// off-link or non-hardware routes, detected WFP redirect filters, and
	// socket 4-tuple mismatches still fail closed.
	InboundLAN bool
}

func bestInterface(a netip.Addr) (uint32, bool) {
	a = a.Unmap()
	if !usable(a) || a.Zone() != "" {
		return 0, false
	}
	var dst windows.Sockaddr
	if a.Is4() {
		dst = &windows.SockaddrInet4{Addr: a.As4()}
	} else {
		dst = &windows.SockaddrInet6{Addr: a.As16()}
	}
	var index uint32
	err := windows.GetBestInterfaceEx(dst, &index)
	return index, err == nil && index != 0
}

var getBestRoute = windows.NewLazySystemDLL("iphlpapi.dll").NewProc("GetBestRoute2")

// SOCKADDR_INET is a union. Use the matching family layout for its IP.
func socketAddress(a netip.Addr) (s windows.RawSockaddrInet) {
	if a.Is4() {
		v4 := (*windows.RawSockaddrInet4)(unsafe.Pointer(&s))
		v4.Family, v4.Addr = windows.AF_INET, a.As4()
	} else if a.Is6() {
		v6 := (*windows.RawSockaddrInet6)(unsafe.Pointer(&s))
		v6.Family, v6.Addr = windows.AF_INET6, a.As16()
	}
	return
}

func socketIP(s windows.RawSockaddrInet) netip.Addr {
	switch s.Family {
	case windows.AF_INET:
		return netip.AddrFrom4((*windows.RawSockaddrInet4)(unsafe.Pointer(&s)).Addr)
	case windows.AF_INET6:
		return netip.AddrFrom16((*windows.RawSockaddrInet6)(unsafe.Pointer(&s)).Addr)
	}
	return netip.Addr{}
}

// A host route can be on-link even outside the adapter's assigned prefix.
// The selected route must match the actual socket and the best interface.
func inspectRoute(index uint32, local, target netip.Addr) (verified, onLink bool) {
	local, target = local.Unmap(), target.Unmap()
	if !usable(local) || !usable(target) || local.Is4() != target.Is4() || getBestRoute.Find() != nil {
		return false, false
	}
	src, dst := socketAddress(local), socketAddress(target)
	var row windows.MibIpForwardRow2
	var bestSource windows.RawSockaddrInet
	status, _, _ := getBestRoute.Call(0, uintptr(index), uintptr(unsafe.Pointer(&src)), uintptr(unsafe.Pointer(&dst)),
		0, uintptr(unsafe.Pointer(&row)), uintptr(unsafe.Pointer(&bestSource)))
	if status != 0 {
		return false, false
	}
	return routeEvidence(index, local, row, bestSource)
}

func routeEvidence(index uint32, local netip.Addr, row windows.MibIpForwardRow2, source windows.RawSockaddrInet) (verified, onLink bool) {
	if row.InterfaceIndex != index || row.Loopback != 0 || socketIP(source) != local || row.NextHop.Family != source.Family {
		return false, false
	}
	hop := socketIP(row.NextHop)
	return hop.IsUnspecified() || usable(hop), hop.IsUnspecified()
}

func virtual(name string) bool {
	name = strings.ToLower(name)
	for _, s := range []string{"wintun", "tun", "tap-", "clash", "vpn", "wireguard", "tailscale", "zerotier", "sing-box", "mihomo", "proxy", "windivert"} {
		if strings.Contains(name, s) {
			return true
		}
	}
	return false
}

func inspectAdapters(local, target netip.Addr) (o Observation) {
	index, found := bestInterface(target)
	adapters, err := net.Interfaces()
	if err != nil {
		return Observation{}
	}
	for _, iface := range adapters {
		if iface.Flags&net.FlagUp == 0 || iface.Flags&net.FlagLoopback != 0 {
			continue
		}
		row := windows.MibIfRow2{InterfaceIndex: uint32(iface.Index)}
		if windows.GetIfEntry2Ex(windows.MibIfEntryNormalWithoutStatistics, &row) != nil {
			return Observation{ProxyRisk: o.ProxyRisk}
		}
		if virtual(iface.Name) || virtual(windows.UTF16ToString(row.Description[:])) ||
			row.Type == windows.IF_TYPE_TUNNEL || row.Type == windows.IF_TYPE_PPP || row.TunnelType != 0 {
			o.ProxyRisk = true
		}
		if !found || row.InterfaceIndex != index {
			continue
		}
		const hardwareInterface = 1
		o.InterfacesVerified = row.InterfaceAndOperStatusFlags&hardwareInterface != 0 && row.OperStatus == windows.IfOperStatusUp &&
			(row.Type == windows.IF_TYPE_ETHERNET_CSMACD || row.Type == windows.IF_TYPE_IEEE80211)
		addresses, err := iface.Addrs()
		if err != nil {
			return Observation{ProxyRisk: o.ProxyRisk}
		}
		for _, addr := range addresses {
			if prefix, err := netip.ParsePrefix(addr.String()); err == nil && prefix.Addr().Unmap() == local.Unmap() {
				o.RoutesVerified, o.OnLink = inspectRoute(index, local, target)
				o.LocalSubnet = prefix.Bits() > 0 && prefix.Contains(target.Unmap())
				break
			}
		}
	}
	o.InterfacesVerified = o.InterfacesVerified && !o.ProxyRisk
	return o
}

func proxyEnv(get func(string) string) (configured, exclusions bool) {
	for _, key := range []string{"HTTP_PROXY", "HTTPS_PROXY", "ALL_PROXY", "NO_PROXY"} {
		if strings.TrimSpace(get(key)) != "" || strings.TrimSpace(get(strings.ToLower(key))) != "" {
			if key == "NO_PROXY" {
				exclusions = true
			} else {
				configured = true
			}
		}
	}
	return
}

func systemProxy() (risk, known bool) {
	regRisk, regKnown := registryProxy()
	apiRisk, apiKnown := winHTTPProxy()
	return regRisk || apiRisk, regKnown && apiKnown
}

func registryProxy() (risk, known bool) {
	const settings = `Software\Microsoft\Windows\CurrentVersion\Internet Settings`
	for _, root := range []registry.Key{registry.CURRENT_USER, registry.LOCAL_MACHINE} {
		key, err := registry.OpenKey(root, settings, registry.QUERY_VALUE)
		if err != nil {
			return risk, false
		}
		defer key.Close()
		enabled, _, err := key.GetIntegerValue("ProxyEnable")
		if err != nil && !errors.Is(err, registry.ErrNotExist) {
			return risk, false
		}
		risk = risk || enabled != 0
		url, _, err := key.GetStringValue("AutoConfigURL")
		if err != nil && !errors.Is(err, registry.ErrNotExist) {
			return risk, false
		}
		risk = risk || strings.TrimSpace(url) != ""
		auto, _, err := key.GetIntegerValue("AutoDetect")
		if err != nil && !errors.Is(err, registry.ErrNotExist) {
			return risk, false
		}
		risk = risk || auto != 0
	}
	return risk, true
}

func (p WindowsProbe) Inspect(local, target netip.Addr) Observation {
	o := inspectAdapters(local, target)
	if p.InboundLAN {
		o.ProxyRiskExcluded = o.InterfacesVerified && o.RoutesVerified && o.LocalSubnet && o.OnLink && !o.ProxyRisk
	} else {
		proxy, known := systemProxy()
		env, exclusions := proxyEnv(os.Getenv)
		// NO_PROXY is a hint, never proof of an application exclusion.
		o.ProxyRisk = o.ProxyRisk || env || proxy
		o.ProxyRiskExcluded = known && !o.ProxyRisk && !exclusions
	}
	redirect, checked := redirectFilters()
	o.RedirectRisk = redirect
	if p.InboundLAN {
		// Non-admin Windows sessions receive ERROR_ACCESS_DENIED from FwpmEngineOpen0.
		// Fail closed whenever WFP detects a redirect filter, and require both kernel
		// socket 4-tuple cross-checking and verified hardware on-link subnet evidence.
		o.RedirectRiskExcluded = !redirect && p.Unredirected != nil && p.Unredirected(local, target) &&
			o.InterfacesVerified && o.RoutesVerified && o.LocalSubnet && o.OnLink
	} else {
		o.RedirectRiskExcluded = checked && !redirect && p.Unredirected != nil && p.Unredirected(local, target)
	}
	return o
}
