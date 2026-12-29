// Package netguard gates one authenticated transport. Connection reports are
// descriptive only. Only a live permit from Guard authorizes transmission.
package netguard

import (
	"context"
	"encoding/json"
	"net/netip"
	"sync"
	"time"
)

const (
	LAN     = "lan"
	IPv6    = "ipv6_direct"
	IPv4    = "ipv4_direct"
	Overlay = "overlay_direct"
	Paused  = "unverified_paused"
	Offline = "offline"
)

type Evidence struct {
	InterfacesVerified   bool `json:"interfacesVerified"`
	RoutesVerified       bool `json:"routesVerified"`
	ProxyRiskExcluded    bool `json:"proxyRiskExcluded"`
	RedirectRiskExcluded bool `json:"redirectRiskExcluded"`
}

func (e Evidence) complete() bool {
	return e.InterfacesVerified && e.RoutesVerified && e.ProxyRiskExcluded && e.RedirectRiskExcluded
}

type SelectedPair struct {
	LocalType  string `json:"localType"`
	RemoteType string `json:"remoteType"`
}

func candidate(s string) bool { return s == "host" || s == "srflx" || s == "prflx" }

func (p SelectedPair) Direct() bool { return candidate(p.LocalType) && candidate(p.RemoteType) }

type Connection struct {
	Kind                string        `json:"kind"`
	State               string        `json:"state"`
	LANPermission       string        `json:"lanPermission"`
	TransmissionAllowed bool          `json:"transmissionAllowed"`
	Evidence            *Evidence     `json:"evidence,omitempty"`
	SelectedPair        *SelectedPair `json:"selectedPair,omitempty"`
	Reason              string        `json:"reason,omitempty"`
	RTTMs               int64         `json:"rttMs,omitempty"`
}

// Path comes from the current authenticated transport and the peer's
// independent checks, never from a diagnostics message or an offer.
type Path struct {
	Local, Target                netip.Addr
	State, LANPermission         string
	Peer                         Evidence
	Pair                         SelectedPair
	PairVerified, ConfigVerified bool
	TURN, UPnP, PCP, PortMapping bool
	RTT                          time.Duration
}

type Observation struct {
	Evidence
	LocalSubnet, OnLink     bool
	ProxyRisk, RedirectRisk bool
}
type Probe interface {
	Inspect(local, target netip.Addr) Observation
}

// Authenticate must freshly verify peer identity and return current transport
// facts on every call. A nil function or any error keeps the gate shut.
type Authenticate func(context.Context) (Path, error)

type Guard struct {
	mu         sync.Mutex
	probe      Probe
	generation uint64
	state      Connection
	permit     context.Context
	stop       context.CancelFunc
}

func New(probe Probe) *Guard {
	g := &Guard{probe: probe}
	g.Offline()
	return g
}
func denied(reason string) Connection {
	return Connection{Kind: "connection", State: Paused, LANPermission: "not_required", Reason: reason}
}

func (g *Guard) stopLocked(c Connection) {
	g.generation++
	if g.stop != nil {
		g.stop()
		g.stop = nil
	}
	g.permit = nil
	g.state = c
}

// Changed is also the callback for VPN and selected ICE pair changes.
// Revoke existing permits before doing any further probing or handshaking.
func (g *Guard) Changed() {
	g.mu.Lock()
	defer g.mu.Unlock()
	g.stopLocked(denied("network_changed"))
}
func (g *Guard) Offline() {
	g.mu.Lock()
	defer g.mu.Unlock()
	c := denied("unreachable")
	c.State = Offline
	g.stopLocked(c)
}

// Permit must be checked before each send. Bind outstanding I/O to this
// context so a change interrupts it even if revalidation immediately succeeds.
func (g *Guard) Permit() (context.Context, bool) {
	g.mu.Lock()
	defer g.mu.Unlock()
	return g.permit, g.permit != nil
}
func (g *Guard) Snapshot() Connection {
	g.mu.Lock()
	defer g.mu.Unlock()
	return g.snapshot()
}
func (g *Guard) snapshot() Connection {
	c := g.state
	if c.Evidence != nil {
		e := *c.Evidence
		c.Evidence = &e
	}
	if c.SelectedPair != nil {
		p := *c.SelectedPair
		c.SelectedPair = &p
	}
	return c
}
func (g *Guard) Revalidate(ctx context.Context, auth Authenticate) Connection {
	g.mu.Lock()
	g.stopLocked(denied("insufficient_evidence"))
	epoch := g.generation
	g.mu.Unlock()

	result := denied("insufficient_evidence")
	if auth != nil && g.probe != nil && ctx.Err() == nil {
		if p, err := auth(ctx); err == nil {
			result = evaluate(p, g.probe.Inspect(p.Local, p.Target))
		}
	}
	g.mu.Lock()
	defer g.mu.Unlock()
	if epoch == g.generation && ctx.Err() == nil {
		g.state = result
		if result.TransmissionAllowed {
			g.permit, g.stop = context.WithCancel(context.Background())
		}
	}
	return g.snapshot()
}

func evaluate(p Path, o Observation) Connection {
	c := denied("insufficient_evidence")
	if p.RTT > 0 {
		c.RTTMs = p.RTT.Milliseconds()
	}
	local, target := p.Local.Unmap(), p.Target.Unmap()
	// A direct ICE pair may still use the local network. A private local
	// address alone is also normal on a WAN connection behind NAT.
	requiresLAN := p.State == LAN || o.LocalSubnet || o.OnLink || target.IsPrivate() ||
		target.IsLinkLocalUnicast() || local.IsLinkLocalUnicast()
	switch p.LANPermission {
	case "not_required", "system_picker", "granted":
	case "not_requested", "requesting", "denied", "revoked", "manual_guidance":
		if requiresLAN {
			c.LANPermission = p.LANPermission
			c.Reason = "permission"
			return c
		}
	default:
		if requiresLAN {
			c.LANPermission = "not_requested"
			c.Reason = "permission"
		}
		return c
	}
	c.LANPermission = p.LANPermission
	if p.TURN || p.Pair.LocalType == "relay" || p.Pair.RemoteType == "relay" {
		c.Reason = "relay"
		return c
	}
	if p.UPnP || p.PCP || p.PortMapping || o.ProxyRisk || o.RedirectRisk {
		c.Reason = "proxy_risk"
		return c
	}
	if !p.ConfigVerified || !p.Peer.complete() || !o.complete() {
		return c
	}
	if !usable(local) || !usable(target) || local.Is4() != target.Is4() || local == target {
		return c
	}
	switch p.State {
	case LAN:
		if !o.LocalSubnet || (!target.IsPrivate() && !target.IsLinkLocalUnicast()) || p.Pair != (SelectedPair{}) || p.PairVerified {
			return c
		}
	case IPv4, IPv6:
		if (p.State == IPv4) != target.Is4() || !p.PairVerified || !p.Pair.Direct() {
			return c
		}
		c.SelectedPair = &p.Pair
	default:
		return c
	}
	c.Reason = ""
	c.State = p.State
	c.TransmissionAllowed = true
	c.Evidence = &o.Evidence
	return c
}
func usable(a netip.Addr) bool {
	return a.IsValid() && !a.IsUnspecified() && !a.IsLoopback() && !a.IsMulticast() && (a.IsGlobalUnicast() || a.IsLinkLocalUnicast())
}

// Interleave preserves intra-family ICE priority. Schedule connectivity
// checks in this order without waiting for a family to time out (RFC 8421).
func Interleave(addrs []netip.Addr) []netip.Addr {
	var v4, v6, out []netip.Addr
	for _, a := range addrs {
		a = a.Unmap()
		if !usable(a) {
			continue
		}
		if a.Is6() {
			v6 = append(v6, a)
		} else {
			v4 = append(v4, a)
		}
	}
	for j := range max(len(v6), len(v4)) {
		if j < len(v6) {
			out = append(out, v6[j])
		}
		if j < len(v4) {
			out = append(out, v4[j])
		}
	}
	return out
}

// Diagnostic deliberately has no free-form input fields. Only the internal
// decision (already allowlisted) crosses the logging boundary.
type Diagnostic struct {
	State    string        `json:"state"`
	RTTMs    int64         `json:"rttMs,omitempty"`
	Pair     *SelectedPair `json:"selectedPair,omitempty"`
	Reason   string        `json:"reason,omitempty"`
	Stage    string        `json:"stage,omitempty"`
	NextStep string        `json:"nextStep"`
}

func (g *Guard) Diagnostic() Diagnostic {
	c := g.Snapshot()
	d := Diagnostic{c.State, c.RTTMs, c.SelectedPair, c.Reason, "path", "verify_path_and_peer"}
	switch c.Reason {
	case "permission":
		d.Stage = "permission"
		d.NextStep = "request_lan_permission"
	case "relay":
		d.Stage = "ice"
		d.NextStep = "retry_direct_only"
	case "unreachable":
		d.Stage = "connect"
		d.NextStep = "retry_network"
	case "proxy_risk":
		d.NextStep = "check_proxy_and_redirects"
	case "":
		d.Stage = ""
		d.NextStep = "continue"
	}
	return d
}
func (g *Guard) LogLine() string {
	data, _ := json.Marshal(g.Diagnostic())
	return string(data)
}
