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
