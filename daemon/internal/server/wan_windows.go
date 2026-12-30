package server

import (
	"context"
	"encoding/json/v2"
	"io"
	"net"
	"net/http"
	"strings"
	"time"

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

// Never serialize local adapter addresses, firewall information or the
// diagnostic mapping into the phone's remoteAccess settings.
type wanObservations struct {
	natType, publicIPv4, signalHealth, lastProbeUTC string
}

func (s *Server) wanSettings() store.WANSettings {
	s.wanMu.Lock()
	defer s.wanMu.Unlock()
	return s.wan
}

func (s *Server) remoteAccess() remoteAccess {
	r, _ := s.remoteEndpoints(s.wanSettings())
	return r
}

func (s *Server) remoteEndpoints(w store.WANSettings) (remoteAccess, wanObservations) {
	bind := s.businessListener.Addr().(*net.TCPAddr).AddrPort()
	r := remoteAccess{Port: bind.Port(), Endpoints: []netguard.RemoteEndpoint{}, NATType: stun.Unknown}
	if w.Enabled {
		r.WANSettings = w
		r.Endpoints, r.CustomEndpoint = netguard.DetectRemoteEndpointsForListener(bind, w.AllowOverlay, w.CustomEndpoint)
		for _, ep := range r.Endpoints {
			if ep.Mode == netguard.IPv6 && ep.Label == "IPv6" {
				r.NATType = stun.IPv6Direct
			}
		}
	}
	s.wanMu.Lock()
	defer s.wanMu.Unlock()
	if !s.wan.Equal(w) {
		// Settings changed during adapter enumeration. Do not disclose a
		// now-disabled policy or mix observations from different networks.
		return remoteAccess{Port: bind.Port(), Endpoints: []netguard.RemoteEndpoint{}, NATType: stun.Unknown}, wanObservations{}
	}
	if worker := s.signals; worker != nil {
		if r.NATType == stun.Unknown && s.observations.natType != "" {
			r.NATType = s.observations.natType
		}
		r.SignalConnected = worker.published.Load() && !worker.pollFailed.Load()
	}
	return r, s.observations
}

func (s *Server) wanStatus(w store.WANSettings) admin.WANStatus {
	r, obs := s.remoteEndpoints(w)
	lan, v6 := netguard.LANHints(r.Port)
	health := obs.signalHealth
	if !w.Enabled || w.SignalURL == "" {
		health = "off"
	} else if health == "" {
		health = "no_peers"
	}
	return admin.WANStatus{
		Settings: w, Port: r.Port, Endpoints: r.Endpoints, Firewall: netguard.CheckFirewallPort(r.Port),
		NATType: r.NATType, SignalConnected: r.SignalConnected, SignalHealth: health,
		LANAddresses: lan, HasGlobalIPv6: v6, ObservedPublicIPv4: obs.publicIPv4, LastProbeUTC: obs.lastProbeUTC,
		P2PReady: w.Enabled && w.SignalURL != "" && health == "ok" && r.NATType != stun.Symmetric &&
			(v6 || r.NATType == stun.IPv6Direct || r.NATType == stun.Cone),
	}
}

// The explicit test uses only committed settings. Join an existing STUN
// check, and overlap the bounded health request with the UDP exchange.
func (s *Server) probeWAN(parent context.Context) (admin.WANStatus, error) {
	s.wanMu.Lock()
	w, worker := s.wan, s.signals
	s.wanMu.Unlock()
	// Policy revocation must synchronously cancel the network context,
	// including a test that raced with disabling WAN before it began.
	base := parent
	if worker != nil {
		base = worker.ctx
	}
	ctx, cancel := context.WithTimeout(base, 8*time.Second)
	defer cancel()
	stop := context.AfterFunc(parent, cancel)
	defer stop()
	var done chan struct{}
	health := ""
	if w.Enabled && worker != nil {
		if len(w.STUNServers) != 0 {
			done = make(chan struct{})
			select {
			case worker.probeNow <- done:
			case <-ctx.Done():
				return admin.WANStatus{}, ctx.Err()
			}
		}
		if w.SignalURL != "" {
			health = "unreachable"
			if checkSignalHealth(ctx, w.SignalURL) {
				health = "ok"
			}
		}
		if done != nil {
			select {
			case <-done:
			case <-ctx.Done():
				return admin.WANStatus{}, ctx.Err()
			}
		}
	}
	s.wanMu.Lock()
	if worker != s.signals || !s.wan.Equal(w) || ctx.Err() != nil {
		s.wanMu.Unlock()
		return admin.WANStatus{}, admin.ErrAdmin
	}
	s.observations.lastProbeUTC = time.Now().UTC().Format(time.RFC3339Nano)
	s.observations.signalHealth = health
	s.wanMu.Unlock()
	return s.wanStatus(w), nil
}

func checkSignalHealth(ctx context.Context, origin string) bool {
	if origin == "" || !store.ValidSignalURL(origin) {
		return false
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, strings.TrimSuffix(origin, "/")+"/healthz", nil)
	if err != nil {
		return false
	}
	client := http.Client{
		Timeout:       5 * time.Second,
		Transport:     &http.Transport{DisableKeepAlives: true, DisableCompression: true, MaxResponseHeaderBytes: 8192},
		CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
	}
	resp, err := client.Do(req)
	if err != nil {
		return false
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return false
	}
	data, err := io.ReadAll(io.LimitReader(resp.Body, 1025))
	var reply struct {
		OK bool `json:"ok"`
	}
	return err == nil && len(data) <= 1024 && json.Unmarshal(data, &reply) == nil && reply.OK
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
