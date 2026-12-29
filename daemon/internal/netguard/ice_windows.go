package netguard

import (
	"context"
	"net"
	"net/netip"
)

// ICEFilter confines host candidates to eligible adapters. The selected
// route must still pass InspectWAN after the handshake.
func ICEFilter(allowOverlay bool) func(net.IP) bool {
	allowed := map[netip.Addr]bool{}
	for _, adapter := range activeAdapters(true) {
		physical := physicalLAN(&adapter.Row)
		for _, ip := range adapter.Addresses {
			if !ip.IsGlobalUnicast() {
				continue
			}
			if meshIP(ip) || overlayAdapter(&adapter.Row) {
				allowed[ip] = allowOverlay
			} else if physical {
				allowed[ip] = true
			}
		}
	}
	return func(raw net.IP) bool {
		ip, ok := netip.AddrFromSlice(raw)
		return ok && allowed[ip.Unmap()]
	}
}

// AdmitICE is the WAN equivalent of the inbound TCP route check. Its caller
// binds the actual DTLS certificate to the signed negotiation, enforces
// STUN-only configuration and invalidates the permit on any pair change.
// It never accepts evidence from SDP or a remote diagnostics message.
func (g *Guard) AdmitICE(ctx context.Context, local, remote netip.Addr, pair SelectedPair, allowOverlay, loopbackOnly bool) bool {
	g.mu.Lock()
	defer g.mu.Unlock()
	g.stopLocked(denied("insufficient_evidence"))
	if !pair.Direct() {
		g.state = denied("relay")
		return false
	}
	var mode string
	if loopbackOnly {
		if !local.IsLoopback() || !remote.IsLoopback() {
			return false
		}
		mode = "loopback"
	} else {
		mode = InspectWAN(local, remote, allowOverlay)
		if mode == "" {
			return false
		}
	}
	if ctx.Err() != nil {
		return false
	}
	g.state = Connection{Kind: "connection", State: mode, LANPermission: "not_required", TransmissionAllowed: true, SelectedPair: &pair}
	g.permit, g.stop = context.WithCancel(ctx)
	return true
}
