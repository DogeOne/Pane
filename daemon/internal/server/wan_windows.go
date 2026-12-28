package server

import (
	"context"
	"net"

	"pane/daemon/internal/admin"
	"pane/daemon/internal/netguard"
	"pane/daemon/internal/store"
)

type wanClient struct {
	path   netguard.Connection
	permit context.Context
	revoke context.CancelFunc
}

type remoteAccess struct {
	store.WANSettings
	Port      uint16                    `json:"port"`
	Endpoints []netguard.RemoteEndpoint `json:"endpoints"`
}

func (s *Server) wanSettings() store.WANSettings {
	s.wanMu.Lock()
	defer s.wanMu.Unlock()
	return s.wan
}

func (s *Server) remoteAccess() remoteAccess {
	return s.remoteEndpoints(s.wanSettings())
}

func (s *Server) remoteEndpoints(w store.WANSettings) remoteAccess {
	bind := s.businessListener.Addr().(*net.TCPAddr).AddrPort()
	r := remoteAccess{Port: bind.Port(), Endpoints: []netguard.RemoteEndpoint{}}
	if w.Enabled {
		r.WANSettings = w
		r.Endpoints, r.CustomEndpoint = netguard.DetectRemoteEndpointsForListener(bind, w.AllowOverlay, w.CustomEndpoint)
	}
	return r
}

func (s *Server) wanStatus(w store.WANSettings) admin.WANStatus {
	r := s.remoteEndpoints(w)
	return admin.WANStatus{Settings: w, Port: r.Port, Endpoints: r.Endpoints, Firewall: netguard.CheckFirewallPort(r.Port)}
}

func (s *Server) updateWAN(req store.WANSettings) (admin.WANStatus, error) {
	// Commit and revoke under the same lock as socket registration. Even
	// an idle HTTP/2 connection stays registered for its entire lifetime.
	s.wanMu.Lock()
	w, err := s.db.SetWANSettings(req)
	if err == nil {
		s.wan = w
		s.closeWANClients()
	}
	s.wanMu.Unlock()
	if err != nil {
		return admin.WANStatus{}, err
	}
	return s.wanStatus(w), nil
}

// Caller holds wanMu. Close raw sockets so HTTP/2 backpressure cannot
// delay revocation, and leave LAN and still-permitted peers untouched.
func (s *Server) closeWANClients() {
	for conn, client := range s.wanClients {
		if !s.wan.Enabled || client.path.State == netguard.Overlay && !s.wan.AllowOverlay {
			client.revoke()
			_ = conn.Close()
			s.last.CompareAndSwap(&client.path, nil)
		}
	}
}
