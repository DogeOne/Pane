package server

import (
	"context"
	"crypto/tls"
	"net"
	"net/http"
	"net/netip"

	"golang.org/x/sys/windows"
	"pane/daemon/internal/netguard"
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

// The client supplies its independently observed TCP tuple and path checks
// inside TLS. A local forwarder changes that tuple. Matching it is only one
// input: require the Windows adapter, route, proxy and WFP checks as well.
func (s *Server) direct(w http.ResponseWriter, r *http.Request, ln net.Listener, next http.Handler) bool {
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
	stop, err := guard.WatchWindows()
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
	detach := context.AfterFunc(permit, func() { _ = conn.Close() })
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
