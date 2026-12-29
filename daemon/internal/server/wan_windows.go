package server

import (
	"context"
	"net"

	"pane/daemon/internal/admin"
	"pane/daemon/internal/netguard"
	"pane/daemon/internal/store"
	"pane/daemon/internal/stun"
)

type wanClient struct {
	path   netguard.Connection
	permit context.Context
	revoke context.CancelFunc
}

type remoteAccess struct {
	store.WANSettings
	NATType         string                    `json:"natType"`
	SignalConnected bool                      `json:"signalConnected"`
	Port            uint16                    `json:"port"`
	Endpoints       []netguard.RemoteEndpoint `json:"endpoints"`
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
	r := remoteAccess{Port: bind.Port(), Endpoints: []netguard.RemoteEndpoint{}, NATType: stun.Unknown}
	if w.Enabled {
		r.WANSettings = w
		r.Endpoints, r.CustomEndpoint = netguard.DetectRemoteEndpointsForListener(bind, w.AllowOverlay, w.CustomEndpoint)
		s.wanMu.Lock()
		if worker := s.signals; worker != nil && worker.settings.Equal(w) {
			r.NATType = worker.snapshot().NATType
			r.SignalConnected = worker.published.Load() && !worker.pollFailed.Load()
		}
		s.wanMu.Unlock()
	}
	return r
}

func (s *Server) wanStatus(w store.WANSettings) admin.WANStatus {
	r := s.remoteEndpoints(w)
	return admin.WANStatus{Settings: w, Port: r.Port, Endpoints: r.Endpoints, Firewall: netguard.CheckFirewallPort(r.Port), NATType: r.NATType, SignalConnected: r.SignalConnected}
}

func (s *Server) updateWAN(req admin.WANUpdate) (admin.WANStatus, error) {
	// Commit and revoke under the same lock as socket registration. Even
	// an idle HTTP/2 connection stays registered for its entire lifetime.
	s.wanMu.Lock()
	merged := s.wan
	req.Apply(&merged)
	w, err := s.db.SetWANSettings(merged)
	if err == nil {
		changed := !s.wan.Equal(w)
		s.wan = w
		s.closeWANClients()
		if changed {
			s.restartSignalsLocked()
		}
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
