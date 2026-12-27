package netguard

import (
	"errors"
	"net"
	"net/netip"
	"os"
	"strings"

	"golang.org/x/sys/windows"
	"golang.org/x/sys/windows/registry"
)

// WindowsProbe only reads local state. A clean WFP snapshot alone does
// not prove a particular socket was never redirected. Require independent
// flow evidence too, e.g. from an audited per-flow policy integration.
type WindowsProbe struct {
	Unredirected func(local, target netip.Addr) bool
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

func virtual(name string) bool {
	name = strings.ToLower(name)
	for _, s := range []string{"wintun", "tun", "tap-", "clash", "vpn", "wireguard", "tailscale", "zerotier", "sing-box", "mihomo", "proxy", "windivert"} {
		if strings.Contains(name, s) {
			return true
		}
	}
	return false
}

func inspectAdapters(local, target netip.Addr) (interfaces, routes, localSubnet, risk bool) {
	index, found := bestInterface(target)
	adapters, err := net.Interfaces()
	if err != nil {
		return false, false, false, false
	}
	for _, iface := range adapters {
		if iface.Flags&net.FlagUp == 0 || iface.Flags&net.FlagLoopback != 0 {
			continue
		}
		row := windows.MibIfRow2{InterfaceIndex: uint32(iface.Index)}
		if windows.GetIfEntry2Ex(windows.MibIfEntryNormalWithoutStatistics, &row) != nil {
			return false, false, false, risk
		}
		if virtual(iface.Name) || virtual(windows.UTF16ToString(row.Description[:])) ||
			row.Type == windows.IF_TYPE_TUNNEL || row.Type == windows.IF_TYPE_PPP || row.TunnelType != 0 {
			risk = true
		}
		if !found || row.InterfaceIndex != index {
			continue
		}
		const hardwareInterface = 1
		interfaces = row.InterfaceAndOperStatusFlags&hardwareInterface != 0 && row.OperStatus == windows.IfOperStatusUp &&
			(row.Type == windows.IF_TYPE_ETHERNET_CSMACD || row.Type == windows.IF_TYPE_IEEE80211)
		addresses, err := iface.Addrs()
		if err != nil {
			return false, false, false, risk
		}
		for _, addr := range addresses {
			if prefix, err := netip.ParsePrefix(addr.String()); err == nil && prefix.Addr().Unmap() == local.Unmap() {
				routes = true
				localSubnet = prefix.Bits() > 0 && prefix.Contains(target.Unmap())
			}
		}
	}
	return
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
	interfaces, routes, localSubnet, tunnel := inspectAdapters(local, target)
	proxy, known := systemProxy()
	env, exclusions := proxyEnv(os.Getenv)
	// NO_PROXY is a hint, never proof of an application exclusion.
	risk := env || proxy || tunnel
	redirect, checked := redirectFilters()
	return Observation{
		Evidence: Evidence{
			InterfacesVerified: interfaces && !tunnel, RoutesVerified: routes,
			ProxyRiskExcluded:    known && !risk && !exclusions,
			RedirectRiskExcluded: checked && !redirect && p.Unredirected != nil && p.Unredirected(local, target),
		},
		LocalSubnet: localSubnet, ProxyRisk: risk, RedirectRisk: redirect,
	}
}
