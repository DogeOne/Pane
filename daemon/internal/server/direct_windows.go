package server

import (
	"context"
	"crypto/tls"
	"net"
	"net/http"
	"net/netip"

	"golang.org/x/sys/windows"
	"pane/daemon/internal/netguard"
	"pane/daemon/internal/p2p"
	"pane/daemon/internal/transport/mtls"
)

type socketKey struct{}
type pathKey struct{}

func endpoint(addr netip.AddrPort) netip.AddrPort {
	return netip.AddrPortFrom(addr.Addr().Unmap(), addr.Port())
}

func socketEndpoint(sa windows.Sockaddr) netip.AddrPort {
	switch a := sa.(type) {
	case *windows.SockaddrInet4:
		return netip.AddrPortFrom(netip.AddrFrom4(a.Addr), uint16(a.Port))
	case *windows.SockaddrInet6:
		if a.ZoneId == 0 {
			return netip.AddrPortFrom(netip.AddrFrom16(a.Addr).Unmap(), uint16(a.Port))
		}
	}
	return netip.AddrPort{}
}

// Cross-check the actual connected Winsock handle, the bound service port
// and the reverse tuple observed by the TLS peer. Never trust forwarded
// addresses, a peer's diagnostics payload, or an interface name alone.
func socketMatches(conn net.Conn, local, remote netip.AddrPort) bool {
	tcp, ok := conn.(*net.TCPConn)
	if !ok {
		return false
	}
	raw, err := tcp.SyscallConn()
	if err != nil {
		return false
	}
	matched := false
	err = raw.Control(func(fd uintptr) {
		src, e1 := windows.Getsockname(windows.Handle(fd))
		dst, e2 := windows.Getpeername(windows.Handle(fd))
		matched = e1 == nil && e2 == nil && socketEndpoint(src) == local && socketEndpoint(dst) == remote
	})
	return err == nil && matched
}

type lanProbe struct{ netguard.WindowsProbe }

func (p lanProbe) Inspect(local, remote netip.Addr) netguard.Observation {
	o := p.WindowsProbe.Inspect(local, remote)
	o.RoutesVerified = o.RoutesVerified && o.OnLink
	return o
}

// Only the business listener can fall back to WAN. The pairing handler
// calls directLAN exclusively, even while remote access is enabled.
func (s *Server) direct(w http.ResponseWriter, r *http.Request, ln net.Listener, next http.Handler) bool {
	if _, ok := mtls.Peer(r.Context()); !ok || ln != s.businessListener {
		return false
	}
	conn, life := mtls.Link(r.Context())
	if tunnel, ok := conn.(*p2p.TunnelConn); ok {
		return life.Err() == nil && serveWANClient(w, r, next, s.admitP2P(r, tunnel))
	}
	// An explicit loopback bind retains its local admission path. Legacy
	// evidence may describe either a LAN or a WAN and still probes LAN first.
	if (ln.Addr().(*net.TCPAddr).IP.IsLoopback() || !wanOnly(r.Header)) && s.directLAN(w, r, ln, next) {
		return true
	}
	return s.directWAN(w, r, ln, next, netguard.InspectWAN)
}

func wanOnly(h http.Header) bool {
	values := h.Values("Pane-Direct-Evidence")
	return len(values) == 1 && (values[0] == "wan,no-captive-portal" || values[0] == "overlay,no-captive-portal")
}

func (s *Server) directWAN(w http.ResponseWriter, r *http.Request, ln net.Listener, next http.Handler, inspect wanProbe) bool {
	return serveWANClient(w, r, next, s.admitWAN(r, ln, inspect))
}

// A tunnel's WAN permit is a child of the bridge context, covering both
// transport invalidation and policy revocation for every HTTP/2 stream.
func serveWANClient(w http.ResponseWriter, r *http.Request, next http.Handler, client *wanClient) bool {
	if client == nil {
		return false
	}
	ctx, cancel := context.WithCancel(r.Context())
	defer cancel()
	detach := context.AfterFunc(client.permit, cancel)
	defer detach()
	if client.permit.Err() != nil || ctx.Err() != nil {
		return false
	}
	next.ServeHTTP(w, r.WithContext(context.WithValue(ctx, pathKey{}, client.path)))
	return true
}

// The client supplies its independently observed TCP tuple and path checks
// inside TLS. A local forwarder changes that tuple. Matching it is only one
// input: require the Windows adapter, route, proxy and WFP checks as well.
func (s *Server) directLAN(w http.ResponseWriter, r *http.Request, ln net.Listener, next http.Handler) bool {
	var conn net.Conn
	if c, ok := r.Context().Value(socketKey{}).(net.Conn); ok {
		conn = c.(*tls.Conn).NetConn()
	} else {
		conn, _ = mtls.Link(r.Context())
	}
	local := endpoint(conn.LocalAddr().(*net.TCPAddr).AddrPort())
	remote := endpoint(conn.RemoteAddr().(*net.TCPAddr).AddrPort())
	// A deliberately loopback-bound test/local listener cannot receive LAN
	// traffic. Never make an exception for a loopback peer on a wildcard bind.
	if ln.Addr().(*net.TCPAddr).IP.IsLoopback() && local.Addr().IsLoopback() && remote.Addr().IsLoopback() {
		next.ServeHTTP(w, r.WithContext(context.WithValue(r.Context(), pathKey{}, "loopback")))
		return true
	}
	reportedLocal, e1 := netip.ParseAddrPort(r.Header.Get("Pane-Client-Endpoint"))
	reportedRemote, e2 := netip.ParseAddrPort(r.Header.Get("Pane-Server-Endpoint"))
	probe := netguard.WindowsProbe{
		InboundLAN: true,
		Unredirected: func(_, _ netip.Addr) bool {
			return e1 == nil && e2 == nil && endpoint(reportedLocal) == remote && endpoint(reportedRemote) == local &&
				local.Port() == ln.Addr().(*net.TCPAddr).AddrPort().Port() && socketMatches(conn, local, remote)
		},
	}
	guard := netguard.New(lanProbe{probe})
	stop, err := guard.Watch(&s.network, netguard.AddressFamily(local.Addr()))
	if err != nil {
		return false
	}
	defer stop()
	path := guard.Revalidate(r.Context(), func(ctx context.Context) (netguard.Path, error) {
		if peer, ok := mtls.Peer(ctx); ok {
			if _, err := s.db.PeerBySPKI(r.TLS.PeerCertificates[0].RawSubjectPublicKeyInfo); err != nil || peer.PeerCertificateKeyFingerprint != peer.PairedIdentityFingerprint {
				return netguard.Path{}, context.Canceled
			}
		}
		p := netguard.Path{Local: local.Addr(), Target: remote.Addr(), State: netguard.LAN, LANPermission: r.Header.Get("Pane-LAN-Permission"), ConfigVerified: true}
		if r.Header.Get("Pane-Direct-Evidence") == "interfaces,routes,no-proxy,no-redirect" {
			p.Peer = netguard.Evidence{InterfacesVerified: true, RoutesVerified: true, ProxyRiskExcluded: true, RedirectRiskExcluded: true}
		}
		return p, nil
	})
	s.last.Store(&path)
	permit, ok := guard.Permit()
	if !ok || permit.Err() != nil {
		return false
	}
	// Invalidate writes already blocked by HTTP/2 backpressure on a route change.
	detach := context.AfterFunc(permit, func() {
		paused := guard.Snapshot()
		s.last.CompareAndSwap(&path, &paused)
		_ = conn.Close()
	})
	defer detach()
	ctx, cancel := context.WithCancel(r.Context())
	defer cancel()
	forward := context.AfterFunc(permit, cancel)
	defer forward()
	if permit.Err() != nil {
		return false
	}
	next.ServeHTTP(w, r.WithContext(context.WithValue(ctx, pathKey{}, path)))
	return true
}

func wanEvidence(h http.Header, overlay bool) bool {
	values := h.Values("Pane-Direct-Evidence")
	if len(values) != 1 {
		return false
	}
	switch values[0] {
	case "interfaces,routes,no-proxy,no-redirect", "wan,no-captive-portal":
		return true
	case "overlay,no-captive-portal":
		return overlay
	}
	return false
}

// IPv4 address/port translation changes the peer's view of either end of
// the flow. For native IPv6, cross-check any supplied reverse endpoints.
func wanTuple(h http.Header, mode string, local, remote netip.AddrPort) bool {
	for name, want := range map[string]netip.AddrPort{"Pane-Client-Endpoint": remote, "Pane-Server-Endpoint": local} {
		values := h.Values(name)
		if len(values) == 0 {
			continue
		}
		reported, err := netip.ParseAddrPort(values[0])
		if len(values) != 1 || err != nil || reported.Port() == 0 || reported.Addr().Zone() != "" ||
			!reported.Addr().Unmap().IsGlobalUnicast() || mode == netguard.IPv6 && endpoint(reported) != want {
			return false
		}
	}
	return true
}

type wanProbe func(local, remote netip.Addr, allowOverlay bool) string

func (s *Server) verifiedPeer(r *http.Request) (mtls.Binding, bool) {
	peer, ok := mtls.Peer(r.Context())
	if !ok || !peer.MutualVerification || r.TLS == nil || r.TLS.Version != tls.VersionTLS13 ||
		len(r.TLS.PeerCertificates) == 0 || peer.PeerCertificateKeyFingerprint != peer.PairedIdentityFingerprint {
		return mtls.Binding{}, false
	}
	device, err := s.db.PeerBySPKI(r.TLS.PeerCertificates[0].RawSubjectPublicKeyInfo)
	return peer, err == nil && device.ID == peer.DeviceID && device.Fingerprint == peer.PairedIdentityFingerprint
}

// Caller holds wanMu. Loopback ICE is only possible on a loopback-only host.
func (s *Server) allowTunnel(path netguard.Connection) bool {
	return !s.closed.Load() && s.wan.Enabled && path.TransmissionAllowed && path.SelectedPair != nil && path.SelectedPair.Direct() &&
		(allowedWANMode(path.State, s.wan.AllowOverlay) || path.State == "loopback" && s.businessListener.Addr().(*net.TCPAddr).IP.IsLoopback())
}

func (s *Server) admitP2P(r *http.Request, tunnel *p2p.TunnelConn) *wanClient {
	s.wanMu.Lock()
	defer s.wanMu.Unlock()
	peer, ok := s.verifiedPeer(r)
	if !ok || peer.DeviceID != tunnel.PeerID() {
		return nil
	}
	client := s.wanClients[tunnel]
	if client == nil || client.permit.Err() != nil || !s.allowTunnel(client.path) || !tunnel.Allowed() {
		return nil
	}
	s.last.Store(&client.path)
	return client
}

func (s *Server) admitWAN(r *http.Request, ln net.Listener, inspect wanProbe) *wanClient {
	s.wanMu.Lock()
	defer s.wanMu.Unlock()
	if !s.wan.Enabled || !wanEvidence(r.Header, s.wan.AllowOverlay) {
		return nil
	}
	if _, ok := s.verifiedPeer(r); !ok {
		return nil
	}
	conn, life := mtls.Link(r.Context())
	local := endpoint(conn.LocalAddr().(*net.TCPAddr).AddrPort())
	remote := endpoint(conn.RemoteAddr().(*net.TCPAddr).AddrPort())
	if local.Port() != ln.Addr().(*net.TCPAddr).AddrPort().Port() || !socketMatches(conn, local, remote) {
		return nil
	}

	// The tuple is immutable for this TCP socket. Subscribe before inspecting
	// it, and retain the watcher between requests and while HTTP/2 is idle.
	client := s.wanClients[conn]
	if client == nil {
		valid, changed := context.WithCancel(life)
		client = &wanClient{permit: valid, revoke: changed}
		stop, err := s.network.Subscribe(netguard.AddressFamily(local.Addr()), func() {
			paused := netguard.Connection{Kind: "connection", State: netguard.Paused, LANPermission: "not_required", Reason: "network_changed"}
			s.last.CompareAndSwap(&client.path, &paused)
			changed()
		})
		if err != nil {
			changed()
			return nil
		}
		mode := inspect(local.Addr(), remote.Addr(), s.wan.AllowOverlay)
		if !allowedWANMode(mode, s.wan.AllowOverlay) || !wanTuple(r.Header, mode, local, remote) ||
			valid.Err() != nil || r.Context().Err() != nil {
			stop()
			changed()
			return nil
		}
		client.path = netguard.Connection{
			Kind: "connection", State: mode, LANPermission: "not_required", TransmissionAllowed: true,
			Evidence: &netguard.Evidence{InterfacesVerified: true, RoutesVerified: true, ProxyRiskExcluded: true, RedirectRiskExcluded: true},
		}
		s.wanClients[conn] = client
		context.AfterFunc(valid, func() {
			s.last.CompareAndSwap(&client.path, nil)
			_ = conn.Close()
			stop()
			s.wanMu.Lock()
			delete(s.wanClients, conn)
			s.wanMu.Unlock()
		})
	} else if client.permit.Err() != nil || !allowedWANMode(client.path.State, s.wan.AllowOverlay) || !wanTuple(r.Header, client.path.State, local, remote) {
		return nil
	}
	s.last.Store(&client.path)
	if client.permit.Err() != nil {
		s.last.CompareAndSwap(&client.path, nil)
		return nil
	}
	return client
}

func allowedWANMode(mode string, overlay bool) bool {
	return mode == netguard.IPv4 || mode == netguard.IPv6 || mode == netguard.Overlay && overlay
}
