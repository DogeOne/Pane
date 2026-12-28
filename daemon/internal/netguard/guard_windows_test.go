package netguard

import (
	"context"
	"encoding/json"
	"errors"
	"net"
	"net/netip"
	"slices"
	"strings"
	"testing"
	"time"

	"golang.org/x/sys/windows"

	"pane/daemon/internal/scheduler"
)

type fake struct{ Observation }

func (f fake) Inspect(netip.Addr, netip.Addr) Observation { return f.Observation }

var full = Evidence{true, true, true, true}

func sample() Path {
	return Path{Local: netip.MustParseAddr("192.168.12.7"), Target: netip.MustParseAddr("192.168.12.35"),
		State: IPv4, LANPermission: "not_required", Peer: full, Pair: SelectedPair{"host", "srflx"},
		PairVerified: true, ConfigVerified: true, RTT: 42 * time.Millisecond}
}
func verified(p Path) Authenticate {
	return func(context.Context) (Path, error) { return p, nil }
}
func check(t *testing.T, g *Guard, c Connection, want string) {
	t.Helper()
	_, ok := g.Permit()
	if ok != c.TransmissionAllowed || ok != (want == "") || c.Reason != want || ok != (c.Evidence != nil) {
		t.Fatalf("%+v want %s", c, want)
	}
	raw, err := json.Marshal(c)
	if err != nil {
		t.Fatal(err)
	}
	if _, err = scheduler.Encode(scheduler.Message{Version: 1, MessageID: "m", RequestID: "r", Lane: "control", Payload: raw}); err != nil {
		t.Fatal("schema", err)
	}
}

func TestA2DecisionMatrix(t *testing.T) {
	const unknown = "insufficient_evidence"
	for _, tc := range []struct {
		name, want string
		change     func(*Path, *Observation)
	}{
		{"app_exclusion_proven", "", func(p *Path, o *Observation) {
			o.LocalSubnet = true
			p.State = LAN
			p.PairVerified = false
			p.Pair = SelectedPair{}
			p.LANPermission = "granted"
		}},
		{"private_address_without_lan_proof", unknown, func(p *Path, o *Observation) {
			p.State = LAN
			p.Pair = SelectedPair{}
			p.PairVerified = false
		}},
		{"ipv4_selected", "", func(p *Path, o *Observation) { p.Pair.RemoteType = "prflx" }},
		{"ipv6_selected", "", func(p *Path, o *Observation) {
			p.State = IPv6
			p.Local = netip.MustParseAddr("2001:db8::a")
			p.Target = netip.MustParseAddr("2001:db8::b")
		}},
		{"tun_direct_rule_only", unknown, func(p *Path, o *Observation) { o.RedirectRiskExcluded = false }},
		{"non_wintun_only", unknown, func(p *Path, o *Observation) { o.Evidence = Evidence{InterfacesVerified: true} }},
		{"missing_interface", unknown, func(p *Path, o *Observation) { o.InterfacesVerified = false }},
		{"missing_route", unknown, func(p *Path, o *Observation) { o.RoutesVerified = false }},
		{"unknown_proxy", unknown, func(p *Path, o *Observation) { o.ProxyRiskExcluded = false }},
		{"peer_redirect_unknown", unknown, func(p *Path, o *Observation) { p.Peer.RedirectRiskExcluded = false }},
		{"proxy", "proxy_risk", func(p *Path, o *Observation) { o.ProxyRisk = true }},
		{"wfp", "proxy_risk", func(p *Path, o *Observation) { o.RedirectRisk = true }},
		{"local_relay", "relay", func(p *Path, o *Observation) { p.Pair.LocalType = "relay" }},
		{"remote_relay", "relay", func(p *Path, o *Observation) { p.Pair.RemoteType = "relay" }},
		{"configured_turn", "relay", func(p *Path, o *Observation) { p.TURN = true }},
		{"unknown_config", unknown, func(p *Path, o *Observation) { p.ConfigVerified = false }},
		{"upnp", "proxy_risk", func(p *Path, o *Observation) { p.UPnP = true }},
		{"pcp", "proxy_risk", func(p *Path, o *Observation) { p.PCP = true }},
		{"mapped", "proxy_risk", func(p *Path, o *Observation) { p.PortMapping = true }},
		{"missing_pair", unknown, func(p *Path, o *Observation) { p.Pair = SelectedPair{} }},
		{"stale_pair", unknown, func(p *Path, o *Observation) { p.PairVerified = false }},
		{"wrong_family", unknown, func(p *Path, o *Observation) { p.State = IPv6 }},
		{"lan_revoked", "permission", func(p *Path, o *Observation) { p.State = LAN; p.LANPermission = "revoked" }},
	} {
		t.Run(tc.name, func(t *testing.T) {
			p, o := sample(), Observation{Evidence: full}
			tc.change(&p, &o)
			g := New(fake{o})
			check(t, g, g.Revalidate(t.Context(), verified(p)), tc.want)
		})
	}
}

func TestPauseRevokesInflightAndRequiresFreshIdentity(t *testing.T) {
	g := New(fake{Observation{Evidence: full}})
	check(t, g, g.Snapshot(), "unreachable")
	check(t, g, g.Revalidate(t.Context(), verified(sample())), "")
	permit, _ := g.Permit()
	g.Changed()
	check(t, g, g.Snapshot(), "network_changed")
	if permit.Err() == nil {
		t.Fatal("in-flight work still authorized")
	}
	check(t, g, g.Revalidate(t.Context(), nil), "insufficient_evidence")
	check(t, g, g.Revalidate(t.Context(), func(context.Context) (Path, error) {
		return sample(), errors.New("identity changed")
	}), "insufficient_evidence")
	// A selected-pair change while an otherwise valid proof was in flight.
	check(t, g, g.Revalidate(t.Context(), func(context.Context) (Path, error) {
		g.Changed()
		return sample(), nil
	}), "network_changed")
	check(t, g, g.Revalidate(t.Context(), verified(sample())), "")
	snapshot := g.Snapshot()
	snapshot.SelectedPair.LocalType = "relay"
	if g.Snapshot().SelectedPair.LocalType != "host" {
		t.Fatal("mutable decision")
	}
}

func TestLocalICEPermissionRevalidation(t *testing.T) {
	for _, tc := range []struct {
		name, local, target, state string
		subnet, onLink             bool
	}{
		{"on_link_ipv4", "192.168.12.7", "192.168.12.35", IPv4, true, true},
		{"private_ipv4", "10.0.0.1", "10.1.0.1", IPv4, false, false},
		{"subnet_ipv6", "2001:db8::1", "2001:db8::2", IPv6, true, false},
		{"private_ipv6", "fd00::1", "fd00::2", IPv6, false, false},
		{"link_local", "fe80::1", "fe80::2", IPv6, false, false},
		{"host_route_outside_subnet", "192.0.2.1", "198.51.100.5", IPv4, false, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			g := New(fake{Observation{Evidence: full, LocalSubnet: tc.subnet, OnLink: tc.onLink}})
			p := sample()
			p.Local = netip.MustParseAddr(tc.local)
			p.Target = netip.MustParseAddr(tc.target)
			p.State = tc.state
			p.Pair = SelectedPair{"host", "host"}
			p.LANPermission = "granted"
			check(t, g, g.Revalidate(t.Context(), verified(p)), "")
			permit, _ := g.Permit()
			g.Changed()
			if permit.Err() == nil {
				t.Fatal("old permit survived change")
			}
			for _, permission := range []string{"revoked", "denied", "not_requested", "requesting", "manual_guidance", ""} {
				p.LANPermission = permission
				c := g.Revalidate(t.Context(), verified(p))
				check(t, g, c, "permission")
				if c.State != Paused {
					t.Fatal("local ICE should pause")
				}
			}
			p.LANPermission = "system_picker"
			p.PairVerified = false
			check(t, g, g.Revalidate(t.Context(), verified(p)), "insufficient_evidence")
			p.PairVerified = true
			check(t, g, g.Revalidate(t.Context(), verified(p)), "")
		})
	}
	// Private local address behind NAT, independently verified off-link peer.
	p := sample()
	p.Target = netip.MustParseAddr("198.51.100.5")
	p.LANPermission = "revoked"
	g := New(fake{Observation{Evidence: full}})
	check(t, g, g.Revalidate(t.Context(), verified(p)), "")
}

func TestWindowsRouteEvidence(t *testing.T) {
	for _, tc := range []struct{ local, direct, gateway string }{
		{"192.0.2.1", "0.0.0.0", "192.0.2.254"},
		{"2001:db8::1", "::", "fe80::1"},
	} {
		local := netip.MustParseAddr(tc.local)
		source := socketAddress(local)
		row := windows.MibIpForwardRow2{InterfaceIndex: 7, NextHop: socketAddress(netip.MustParseAddr(tc.direct))}
		if ok, onLink := routeEvidence(7, local, row, source); !ok || !onLink {
			t.Fatal("missed on-link route")
		}
		row.NextHop = socketAddress(netip.MustParseAddr(tc.gateway))
		if ok, onLink := routeEvidence(7, local, row, source); !ok || onLink {
			t.Fatal("gateway misclassified")
		}
		if ok, _ := routeEvidence(8, local, row, source); ok {
			t.Fatal("interface mismatch")
		}
		if ok, _ := routeEvidence(7, local, row, row.NextHop); ok {
			t.Fatal("source mismatch")
		}
		row.NextHop = windows.RawSockaddrInet{}
		if ok, _ := routeEvidence(7, local, row, source); ok {
			t.Fatal("unknown next hop")
		}
	}
}

func TestWinHTTPProxyEvidence(t *testing.T) {
	// Marker values stand in for the first UTF-16 code unit of each
	// allocated string. Neither the probe nor diagnostics need their contents.
	pac, proxy, bypass, empty := uint16('p'), uint16('s'), uint16('b'), uint16(0)
	clearConfig := machineProxyConfig{accessType: winHTTPNoProxy}
	for _, tc := range []struct {
		name                      string
		user                      userProxyConfig
		machine                   machineProxyConfig
		userFailed, machineFailed bool
		reason                    string
	}{
		{name: "direct", machine: clearConfig},
		{name: "empty_proxy", machine: machineProxyConfig{accessType: winHTTPNoProxy, proxy: &empty}},
		{name: "machine_named", machine: machineProxyConfig{accessType: 3, proxy: &proxy, bypass: &bypass}, reason: "proxy_risk"},
		{name: "machine_proxy_despite_no_proxy", machine: machineProxyConfig{accessType: winHTTPNoProxy, proxy: &proxy}, reason: "proxy_risk"},
		{name: "unknown_access_type", machine: machineProxyConfig{accessType: 42}, reason: "proxy_risk"},
		{name: "user_auto_detect", machine: clearConfig, user: userProxyConfig{autoDetect: 1}, reason: "proxy_risk"},
		{name: "user_pac", machine: clearConfig, user: userProxyConfig{pac: &pac}, reason: "proxy_risk"},
		{name: "user_proxy", machine: clearConfig, user: userProxyConfig{proxy: &proxy, bypass: &bypass}, reason: "proxy_risk"},
		{name: "user_failed", machine: clearConfig, userFailed: true, reason: "insufficient_evidence"},
		{name: "machine_failed", machineFailed: true, reason: "insufficient_evidence"},
		{name: "failed_user_still_checks_machine", userFailed: true, machine: machineProxyConfig{accessType: 3}, reason: "proxy_risk"},
		{name: "orphan_bypass", machine: clearConfig, user: userProxyConfig{bypass: &bypass}, reason: "insufficient_evidence"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			users, machines := 0, 0
			alloc := map[*uint16]int{}
			for _, p := range []*uint16{tc.user.pac, tc.user.proxy, tc.user.bypass, tc.machine.proxy, tc.machine.bypass} {
				if p != nil {
					alloc[p]++
				}
			}
			risk, known := queryProxyConfigs(func(u *userProxyConfig) bool {
				users++
				*u = tc.user
				return !tc.userFailed
			}, func(m *machineProxyConfig) bool {
				machines++
				*m = tc.machine
				return !tc.machineFailed
			}, func(p *uint16) { alloc[p]-- })
			if users != 1 || machines != 1 {
				t.Fatal("skipped proxy source")
			}
			for _, n := range alloc {
				if n != 0 {
					t.Fatal("wrong GlobalFree count")
				}
			}
			o := Observation{Evidence: full, ProxyRisk: risk}
			o.ProxyRiskExcluded = known && !risk
			g := New(fake{o})
			check(t, g, g.Revalidate(t.Context(), verified(sample())), tc.reason)
		})
	}
}

func TestDiagnosticRedaction(t *testing.T) {
	g := New(fake{Observation{Evidence: full}})
	p := sample()
	secrets := []string{p.Local.String(), p.Target.String(), "2001:db8::face", `C:\private\secret.txt`, "secret.txt", "chat-body", "private-key", "Bearer-token", "v=0 SDP-body", "raw-signaling"}
	for _, s := range secrets {
		for _, stage := range []string{"pair", "permission", "state", "error"} {
			q := p
			var err error
			switch stage {
			case "pair":
				q.Pair.LocalType = s
			case "permission":
				q.LANPermission = s
			case "state":
				q.State = s
			case "error":
				err = errors.New(s)
			}
			c := g.Revalidate(t.Context(), func(context.Context) (Path, error) { return q, err })
			diag, _ := json.Marshal(g.Diagnostic())
			snap, _ := json.Marshal(c)
			for _, log := range []string{string(diag), string(snap), g.LogLine()} {
				for _, secret := range secrets {
					if strings.Contains(log, secret) {
						t.Fatal("sensitive output")
					}
				}
			}
		}
	}
}
func TestInterleaveAndProxyIndicators(t *testing.T) {
	var in []netip.Addr
	for _, s := range []string{"192.0.2.5", "192.0.2.6", "2001:db8::1", "2001:db8::2", "::1"} {
		in = append(in, netip.MustParseAddr(s))
	}
	if !slices.Equal(Interleave(in), []netip.Addr{in[2], in[0], in[3], in[1]}) {
		t.Fatal("family order")
	}
	for _, s := range []string{"WireGuard", "Clash Meta", "Wintun", "TUN interface", "VPN"} {
		if !virtual(s) {
			t.Fatal(s)
		}
	}
	for _, s := range []string{"HTTP_PROXY", "HTTPS_PROXY", "ALL_PROXY", "http_proxy"} {
		risk, ignored := proxyEnv(func(k string) string {
			if k == s || k == "NO_PROXY" {
				return "*"
			}
			return ""
		})
		if !risk || !ignored {
			t.Fatal(s)
		}
	}
}
func TestWindowsProbeSanitized(t *testing.T) {
	// Documentation destination, local route lookup only. No network packet,
	// setting change, or attempt to authorize an unauthenticated peer.
	p := sample()
	p.Target = netip.MustParseAddr("192.0.2.1")
	p.Local = netip.Addr{}
	p.Peer = Evidence{}
	p.PairVerified = false
	p.RTT = 0
	if index, ok := bestInterface(p.Target); ok {
		if iface, err := net.InterfaceByIndex(int(index)); err == nil {
			addrs, _ := iface.Addrs()
			for _, addr := range addrs {
				if a, err := netip.ParsePrefix(addr.String()); err == nil && a.Addr().Is4() {
					p.Local = a.Addr()
					break
				}
			}
		}
	}
	g := New(WindowsProbe{})
	stop, err := g.WatchWindows()
	if err == nil {
		defer stop()
	} else {
		t.Log("Windows change notifications unavailable")
	}
	c := g.Revalidate(t.Context(), verified(p))
	if c.TransmissionAllowed {
		t.Fatal("unverified route allowed")
	}
	t.Log(g.LogLine())
}

func TestWindowsInboundLANRequiresTupleAndOnLink(t *testing.T) {
	// Documentation off-subnet target must stay blocked even in InboundLAN mode.
	off := WindowsProbe{InboundLAN: true, Unredirected: func(netip.Addr, netip.Addr) bool { return true }}.Inspect(
		netip.MustParseAddr("192.0.2.2"), netip.MustParseAddr("192.0.2.1"))
	if off.complete() {
		t.Fatalf("off-subnet inbound probe unexpectedly complete: %+v", off)
	}
	// Missing socket tuple proof must stay blocked even on a real local subnet.
	noTuple := WindowsProbe{InboundLAN: true}.Inspect(
		netip.MustParseAddr("192.0.2.2"), netip.MustParseAddr("192.0.2.1"))
	if noTuple.RedirectRiskExcluded {
		t.Fatalf("missing Unredirected proof unexpectedly passed: %+v", noTuple)
	}
	// Virtual/tunnel selected adapters must still be classified as virtual and non-hardware.
	if !adapterIsVirtual("Clash", "Wintun Userspace Tunnel", windows.IF_TYPE_ETHERNET_CSMACD, 0) {
		t.Fatal("expected virtual adapter to be flagged")
	}
	if !adapterIsVirtual("eth0", "Tunnel", windows.IF_TYPE_TUNNEL, 0) {
		t.Fatal("expected IF_TYPE_TUNNEL to be flagged")
	}
	if adapterIsHardwareLAN(0, windows.IfOperStatusUp, windows.IF_TYPE_IEEE80211) {
		t.Fatal("non-hardware interface flag should not verify")
	}
	if !adapterIsHardwareLAN(1, windows.IfOperStatusUp, windows.IF_TYPE_IEEE80211) {
		t.Fatal("active hardware Wi-Fi interface should verify")
	}
	// On a real Windows host with an active hardware IPv4 LAN interface, InboundLAN
	// must coexist with active browser proxies / unrelated virtual adapters when the
	// route to a same-subnet neighbor is direct on-link and socket 4-tuple matches.
	ifaces, err := net.Interfaces()
	if err != nil {
		t.Fatal(err)
	}
	for _, iface := range ifaces {
		if iface.Flags&net.FlagUp == 0 || iface.Flags&net.FlagLoopback != 0 {
			continue
		}
		row := windows.MibIfRow2{InterfaceIndex: uint32(iface.Index)}
		if windows.GetIfEntry2Ex(windows.MibIfEntryNormalWithoutStatistics, &row) != nil {
			continue
		}
		if adapterIsVirtual(iface.Name, windows.UTF16ToString(row.Description[:]), row.Type, row.TunnelType) ||
			!adapterIsHardwareLAN(row.InterfaceAndOperStatusFlags, row.OperStatus, row.Type) {
			continue
		}
		addrs, err := iface.Addrs()
		if err != nil {
			continue
		}
		for _, a := range addrs {
			p, err := netip.ParsePrefix(a.String())
			if err != nil || !p.Addr().Is4() || !p.Addr().IsPrivate() || p.Bits() < 8 || p.Bits() > 30 {
				continue
			}
			b := p.Addr().As4()
			b[3] ^= 1
			neighbor := netip.AddrFrom4(b)
			if neighbor == p.Addr() || !p.Contains(neighbor) {
				continue
			}
			obs := WindowsProbe{InboundLAN: true, Unredirected: func(l, r netip.Addr) bool { return l == p.Addr() && r == neighbor }}.Inspect(p.Addr(), neighbor)
			if !obs.complete() || !obs.LocalSubnet || !obs.OnLink || obs.ProxyRisk || obs.RedirectRisk {
				t.Fatalf("real hardware LAN %s (%s -> %s) blocked in InboundLAN mode: %+v", iface.Name, p.Addr(), neighbor, obs)
			}
			return
		}
	}
}
