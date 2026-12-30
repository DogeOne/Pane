package server

import (
	"context"
	"net"
	"net/http"

	"pane/daemon/internal/admin"
	"pane/daemon/internal/crypto"
	"pane/daemon/internal/files"
	"pane/daemon/internal/lifecycle"
	"pane/daemon/internal/netguard"
	"pane/daemon/internal/remotedesktop"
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
func (s *Server) adminStatus(ctx context.Context) (map[string]any, error) {
	status, err := s.status(nil)
	if err != nil {
		return nil, err
	}
	paths, err := s.db.TrashPaths()
	if err != nil {
		return nil, err
	}
	status["trashCount"] = paths.Count()
	status["remoteControl"] = s.remoteControlStatus()
	status["sunshineRunning"] = remotedesktop.ProbeRemote(ctx).SunshineRunning
	return status, nil
}

func (s *Server) remoteControlStatus() admin.RemoteControlStatus {
	v, active := s.remote.Status()
	return admin.RemoteControlStatus{Settings: v, ActiveSession: active}
}

func (s *Server) RemoteControlActive() bool {
	_, active := s.remote.Status()
	return active
}

// StopRemoteControl lets the tray interrupt capture even if the WebView or
// the local admin connection is unavailable.
func (s *Server) StopRemoteControl() admin.RemoteControlStatus {
	s.remote.StopLocal("")
	return s.remoteControlStatus()
}

func (s *Server) serveAdmin(w http.ResponseWriter, r *http.Request) {
	var err error
	var result any = struct{}{}
	switch r.URL.Path {
	case "/remote-control/status", "/remote-control/stop", "/remote-control/disable", "/remote-control/update":
		if r.Method != http.MethodPost || r.URL.RawQuery != "" {
			err = admin.ErrAdmin
		} else if r.URL.Path == "/remote-control/update" {
			var v admin.RemoteControlUpdate
			if v, err = admin.Read[admin.RemoteControlUpdate](r); err == nil {
				if v == (admin.RemoteControlUpdate{}) {
					err = admin.ErrAdmin
				} else {
					err = s.remote.Update(v.Apply)
				}
			}
		} else if _, err = admin.Read[struct{}](r); err == nil {
			switch r.URL.Path {
			case "/remote-control/stop":
				s.StopRemoteControl()
			case "/remote-control/disable":
				err = s.remote.Update(admin.RemoteControlUpdate{Enabled: new(false)}.Apply)
			}
		}
		result = s.remoteControlStatus()
	case "/update/status":
		if r.Method != http.MethodGet || r.URL.RawQuery != "" || r.ContentLength != 0 {
			err = admin.ErrAdmin
		} else {
			result = s.updates.Status()
		}
	case "/update/check", "/update/install":
		if r.Method != http.MethodPost || r.URL.RawQuery != "" {
			err = admin.ErrAdmin
		} else if _, err = admin.Read[struct{}](r); err == nil {
			if r.URL.Path == "/update/check" {
				result, err = s.updates.Check()
			} else {
				result, err = s.updates.Install()
			}
		}
	case "/wan/status":
		if r.Method != http.MethodGet || r.ContentLength != 0 || r.URL.RawQuery != "" {
			err = admin.ErrAdmin
		} else {
			result = s.wanStatus(s.wanSettings())
		}
	case "/admin/wan/probe", "/wan/probe":
		if r.Method != http.MethodPost || r.URL.RawQuery != "" {
			err = admin.ErrAdmin
		} else if r.ContentLength != 0 {
			_, err = admin.Read[struct{}](r)
		}
		if err == nil {
			result, err = s.probeWAN(r.Context())
		}
	case "/wan/update":
		var req admin.WANUpdate
		if r.Method != http.MethodPost || r.URL.RawQuery != "" {
			err = admin.ErrAdmin
		} else if req, err = admin.Read[admin.WANUpdate](r); err == nil {
			if req == (admin.WANUpdate{}) {
				err = admin.ErrAdmin
			} else {
				result, err = s.updateWAN(req)
			}
		}
	case "/pair/invite", "/pair/wait", "/pair/decide", "/pair/cancel", "/pair/closed":
		s.pairing.ServeHTTP(w, r)
		return
	case "/status", "/devices", "/share/list":
		_, err = admin.Read[struct{}](r)
		if err == nil {
			switch r.URL.Path {
			case "/status":
				result, err = s.adminStatus(r.Context())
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
	case "/trash":
		if r.URL.RawQuery != "" {
			err = admin.ErrAdmin
		} else {
			result, _, err = s.reviewTrash(r.Context(), "", false)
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
	case "/trash/confirm", "/trash/recycle-os":
		var req admin.RecycleRequest
		if req, err = admin.Read[admin.RecycleRequest](r); err == nil {
			result, err = s.recycleTrash(r.Context(), req)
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
				s.remote.StopLocal(req.ID)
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
