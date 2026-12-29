package server

import (
	"context"
	"net"
	"net/http"

	"pane/daemon/internal/admin"
	"pane/daemon/internal/agent"
	"pane/daemon/internal/crypto"
	"pane/daemon/internal/files"
	"pane/daemon/internal/lifecycle"
	"pane/daemon/internal/netguard"
	"pane/daemon/internal/store"
)

func (s *Server) status(path any) (map[string]any, error) {
	devices, err := s.db.ActiveIDs()
	if err != nil {
		return nil, err
	}
	if path == nil {
		if last := s.last.Load(); last != nil {
			path = *last
		} else if s.businessListener.Addr().(*net.TCPAddr).IP.IsLoopback() {
			path = "loopback"
		} else {
			path = netguard.New(nil).Snapshot()
		}
	}
	return map[string]any{
		"hostDeviceId": s.db.LocalID(), "hostKeyFingerprint": s.db.Identity().Fingerprint(),
		"pairPort": s.pairListener.Addr().(*net.TCPAddr).Port, "mtlsPort": s.businessListener.Addr().(*net.TCPAddr).Port,
		"pairedDevices": len(devices), "activeShares": len(s.registry.Shares()), "mdns": s.mdns.Active(),
		"netguard": path, "lifecycle": lifecycle.Probe(), "powerLeases": s.power.Active(),
	}, nil
}

// Keep the global review count out of the phone diagnostics response.
func (s *Server) adminStatus() (map[string]any, error) {
	status, err := s.status(nil)
	if err != nil {
		return nil, err
	}
	paths, err := s.db.TrashPaths()
	if err != nil {
		return nil, err
	}
	status["trashCount"] = paths.Count()
	status["activeAgentSessions"], status["pendingApprovals"] = s.agents.Counts()
	status["sunshineRunning"] = agent.ProbeRemote(context.Background()).SunshineRunning
	return status, nil
}

func (s *Server) serveAdmin(w http.ResponseWriter, r *http.Request) {
	var err error
	var result any = struct{}{}
	switch r.URL.Path {
	case "/wan/status":
		if r.Method != http.MethodGet || r.ContentLength != 0 || r.URL.RawQuery != "" {
			err = admin.ErrAdmin
		} else {
			result = s.wanStatus(s.wanSettings())
		}
	case "/wan/update":
		var req store.WANSettings
		if r.Method != http.MethodPost || r.URL.RawQuery != "" {
			err = admin.ErrAdmin
		} else if req, err = admin.Read[store.WANSettings](r); err == nil {
			result, err = s.updateWAN(req)
		}
	case "/pair/invite", "/pair/wait", "/pair/decide", "/pair/cancel", "/pair/closed":
		s.pairing.ServeHTTP(w, r)
		return
	case "/status", "/devices", "/share/list":
		_, err = admin.Read[struct{}](r)
		if err == nil {
			switch r.URL.Path {
			case "/status":
				result, err = s.adminStatus()
			case "/devices":
				result, err = s.db.Devices()
			case "/share/list":
				var list []store.Share
				list, err = s.db.Shares()
				var shares []admin.Share
				for _, x := range list {
					shares = append(shares, admin.Share{ID: x.ID, Path: x.Path, Permissions: x.Permissions})
				}
				result = shares
			}
		}
	case "/trash/list", "/trash/prune":
		if _, err = admin.Read[struct{}](r); err == nil {
			var pruned int
			result, pruned, err = s.reviewTrash(r.Context(), "", r.URL.Path == "/trash/prune")
			if r.URL.Path == "/trash/prune" {
				result = admin.PruneResult{Pruned: pruned}
			}
		}
	case "/trash/restore":
		var req admin.ID
		if req, err = admin.Read[admin.ID](r); err == nil {
			err = s.restoreTrash("", req.ID)
		}
	case "/trash/recycle-os":
		var req admin.RecycleRequest
		if req, err = admin.Read[admin.RecycleRequest](r); err == nil {
			result, err = s.recycleTrash(r.Context(), req.IDs)
		}
	case "/share/add":
		var req admin.Share
		req, err = admin.Read[admin.Share](r)
		if err == nil {
			s.policy.Lock()
			grant := crypto.Nonce()
			err = s.registry.AddGranted(req.ID, req.Path, req.Permissions, grant, func(root files.FileVersion) error {
				return s.db.AddShare(store.Share{ID: req.ID, Grant: grant, Path: req.Path, Permissions: req.Permissions, Root: root})
			})
			s.policy.Unlock()
		}
	case "/share/update":
		var req admin.ShareUpdateRequest
		req, err = admin.Read[admin.ShareUpdateRequest](r)
		if err == nil && req.Permissions == (files.Permissions{}) {
			err = admin.ErrAdmin
		}
		if err == nil {
			s.policy.Lock()
			err = s.registry.UpdatePermissions(req.ID, req.Permissions, func() error {
				share, updateErr := s.db.UpdateSharePermissions(req.ID, req.Permissions)
				result = share
				return updateErr
			})
			s.policy.Unlock()
		}
	case "/share/remove":
		var req admin.ID
		req, err = admin.Read[admin.ID](r)
		if err == nil {
			s.policy.Lock()
			err = s.db.RemoveShare(req.ID)
			if err == nil {
				err = s.registry.Remove(req.ID)
			}
			s.policy.Unlock()
		}
	case "/revoke":
		var req admin.ID
		req, err = admin.Read[admin.ID](r)
		if err == nil {
			err = s.business.RevokeDevice(req.ID)
			if err == nil {
				s.registry.BlockDevice(req.ID)
				s.closeClients(req.ID)
			}
		}
	default:
		w.WriteHeader(http.StatusNotFound)
		return
	}
	admin.Reply(w, result, err)
}
