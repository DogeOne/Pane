// Package desktop owns a Windows host and drives the same authenticated local
// administration API as panectl. No desktop route is registered on a listener.
package desktop

import (
	"context"
	"encoding/json/jsontext"
	"encoding/json/v2"
	"errors"
	"net/netip"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"pane/daemon/internal/admin"
	"pane/daemon/internal/agent"
	"pane/daemon/internal/crypto"
	"pane/daemon/internal/files"
	"pane/daemon/internal/lifecycle"
	"pane/daemon/internal/netguard"
	"pane/daemon/internal/server"
	"pane/daemon/internal/store"
)

type Config struct {
	orcaRunner                             agent.Runner
	openRunKey                             openRunKey
	DataDir, MTLSAddr, PairAddr, FFmpegDir string
	DisableMDNS, StartMinimized            bool
}

func (cfg *Config) normalize() error {
	if cfg.DataDir == "" {
		cfg.DataDir = admin.DefaultDir()
	}
	if cfg.DataDir == "" {
		return errStart
	}
	abs, err := filepath.Abs(cfg.DataDir)
	if err != nil {
		return errStart
	}
	cfg.DataDir = abs
	return nil
}

var (
	errStart       = errors.New("Pane could not start. Check the private directory, share roots and listening ports.")
	errShutdown    = errors.New("Pane could not close all services.")
	errAdmin       = errors.New("adminFailed")
	errInvalidID   = errors.New("invalidID")
	errDuplicate   = errors.New("duplicateID")
	errRoot        = errors.New("invalidRoot")
	errPermissions = errors.New("invalidPermissions")
)

type Controller struct {
	agents                 *agent.Manager
	autostart              autostart
	host                   *server.Server
	client                 *admin.Client
	ctx                    context.Context
	cancel                 context.CancelFunc
	close                  func() error
	wg                     sync.WaitGroup
	pairAddr, businessAddr string
	ffmpeg                 bool
	encoder                atomic.Pointer[encoderStatus]
	owner                  uintptr     // set on the UI thread before the bridge is enabled
	dialog                 *fileDialog // UI thread only, for shutdown during Show
	compare                chan struct{}
	pairMu                 sync.Mutex
	pending                *attempt
	state                  PairState
}

type encoderStatus struct {
	H264 bool `json:"h264"`
	HEVC bool `json:"hevc"`
}

func hasTools(dir string) bool {
	for _, name := range []string{"ffmpeg.exe", "ffprobe.exe"} {
		info, err := os.Stat(filepath.Join(dir, name))
		if err != nil || !info.Mode().IsRegular() {
			return false
		}
	}
	return true
}

func mediaDir(explicit, exe string) (string, bool) {
	if explicit != "" {
		return explicit, hasTools(explicit)
	}
	if filepath.IsAbs(exe) {
		root := filepath.Dir(exe)
		for _, dir := range []string{root, filepath.Join(root, "ffmpeg", "bin")} {
			if hasTools(dir) {
				return dir, true
			}
		}
	}
	_, e1 := exec.LookPath("ffmpeg.exe")
	_, e2 := exec.LookPath("ffprobe.exe")
	return "", e1 == nil && e2 == nil
}

func Start(cfg Config) (*Controller, error) {
	if err := cfg.normalize(); err != nil {
		return nil, err
	}
	exe, _ := os.Executable()
	if cfg.openRunKey == nil {
		cfg.openRunKey = currentUserRunKey
	}
	dir, found := mediaDir(cfg.FFmpegDir, exe)
	host, err := server.Start(server.Config{
		OrcaRunner: cfg.orcaRunner,
		DataDir:    cfg.DataDir, MTLSAddr: cfg.MTLSAddr, PairAddr: cfg.PairAddr,
		AdminAddr: "127.0.0.1:0", DisableMDNS: cfg.DisableMDNS, FFmpegDir: dir,
	})
	if err != nil {
		return nil, errStart
	}
	client, err := admin.Dial(cfg.DataDir)
	if err != nil {
		_ = host.Close()
		return nil, errStart
	}
	ctx, cancel := context.WithCancel(context.Background())
	c := &Controller{
		agents:    host.Agents(),
		autostart: autostart{exe: exe, open: cfg.openRunKey},
		host:      host, client: client, ctx: ctx, cancel: cancel,
		pairAddr: cfg.PairAddr, businessAddr: cfg.MTLSAddr, ffmpeg: found,
		state: PairState{State: "idle"}, compare: make(chan struct{}, 1),
	}
	c.close = sync.OnceValue(func() error {
		cancel()
		c.pairMu.Lock()
		c.reset("idle")
		c.pairMu.Unlock()
		c.wg.Wait()
		client.Close()
		if host.Close() != nil {
			return errShutdown
		}
		return nil
	})
	if found {
		c.wg.Go(func() {
			enc, err := host.ProbeEncoders(ctx)
			c.encoder.Store(&encoderStatus{err == nil && enc.H264.Usable, err == nil && enc.HEVC.Usable})
		})
	}
	return c, nil
}

func (c *Controller) Close() error { return c.close() }

func (c *Controller) AgentOverview() (agent.Dashboard, error) {
	ctx, cancel := context.WithTimeout(c.ctx, 3*time.Second)
	defer cancel()
	d := c.agents.Dashboard(ctx)
	if ctx.Err() != nil {
		return agent.Dashboard{}, errAdmin
	}
	return d, nil
}

func (c *Controller) AgentSession(id string) (agent.Detail, error) {
	ctx, cancel := context.WithTimeout(c.ctx, 8*time.Second)
	defer cancel()
	d, err := c.agents.SessionContext(ctx, id)
	if err != nil {
		return agent.Detail{}, errAdmin
	}
	return d, nil
}

func (c *Controller) DecideAgent(id, decision string) (agent.Decision, error) {
	d, err := c.agents.Decide(c.ctx, "desktop", agent.DecisionRequest{ApprovalID: id, Decision: decision, IdempotencyKey: crypto.Nonce()})
	if errors.Is(err, agent.ErrApprovalClosed) {
		return agent.Decision{}, errors.New("approvalClosed")
	}
	if err != nil {
		return agent.Decision{}, errAdmin
	}
	return d, nil
}

func (c *Controller) call(method string, input, output any) error {
	ctx, cancel := context.WithTimeout(c.ctx, 10*time.Second)
	defer cancel()
	if c.client.Call(ctx, method, input, output) != nil {
		return errAdmin
	}
	return nil
}

type Status struct {
	HostDeviceID        string               `json:"hostDeviceId"`
	Fingerprint         string               `json:"hostKeyFingerprint"`
	ShortFingerprint    string               `json:"shortFingerprint"`
	PairPort            uint16               `json:"pairPort"`
	MTLSPort            uint16               `json:"mtlsPort"`
	LAN                 []string             `json:"lan"`
	LANHint             string               `json:"lanHint"`
	BusinessAddress     string               `json:"businessAddress"`
	PairedDevices       int                  `json:"pairedDevices"`
	ActiveShares        int                  `json:"activeShares"`
	TrashCount          int                  `json:"trashCount"`
	ActiveAgentSessions int                  `json:"activeAgentSessions"`
	PendingApprovals    int                  `json:"pendingApprovals"`
	SunshineRunning     bool                 `json:"sunshineRunning"`
	ActiveConnections   int                  `json:"activeConnections"`
	MDNS                bool                 `json:"mdns"`
	Autostart           bool                 `json:"autostart"`
	AutostartAvailable  bool                 `json:"autostartAvailable"`
	PowerLeases         int                  `json:"powerLeases"`
	Lifecycle           lifecycle.Diagnostic `json:"lifecycle"`
	Netguard            string               `json:"netguard"`
	Direct              bool                 `json:"direct"`
	FFmpeg              bool                 `json:"ffmpeg"`
	NVENC               *encoderStatus       `json:"nvenc"`
}

func (c *Controller) Status() (Status, error) {
	// The admin endpoint returns either a connection report or "loopback".
	var report struct {
		Status
		Path jsontext.Value `json:"netguard"`
	}
	if err := c.call("status", nil, &report); err != nil || !crypto.ValidDigest(report.Fingerprint) {
		return Status{}, errAdmin
	}
	s := report.Status
	s.ShortFingerprint = s.Fingerprint[:16]
	if string(report.Path) == `"loopback"` {
		s.Netguard = "loopback"
	} else {
		var conn netguard.Connection
		if json.Unmarshal(report.Path, &conn) != nil {
			return Status{}, errAdmin
		}
		s.Netguard, s.Direct = conn.State, conn.TransmissionAllowed
	}
	s.LAN = netguard.LANAddresses()
	s.LANHint = suggest(c.pairAddr, s.PairPort, s.LAN)
	s.BusinessAddress = suggest(c.businessAddr, s.MTLSPort, s.LAN)
	s.FFmpeg, s.NVENC = c.ffmpeg, c.encoder.Load()
	s.ActiveConnections = c.host.ActiveConnections()
	enabled, err := c.autostart.Enabled()
	s.Autostart, s.AutostartAvailable = enabled, err == nil
	return s, nil
}

func (c *Controller) SetAutostart(enabled bool) (bool, error) {
	value, err := c.autostart.SetEnabled(enabled)
	if err != nil {
		return false, errors.New("autostartFailed")
	}
	return value, nil
}

func suggest(bind string, port uint16, lan []string) string {
	addr, _ := netip.ParseAddrPort(bind)
	ip := addr.Addr().Unmap()
	if !ip.IsValid() || ip.IsUnspecified() {
		for _, s := range lan {
			a, err := netip.ParseAddr(s)
			if err == nil && (!ip.Is4() || a.Is4()) {
				return netip.AddrPortFrom(a, port).String()
			}
		}
		return ""
	}
	// A private listener can itself be bound to a virtual adapter. Only
	// suggest it if it survived the same checks as a wildcard candidate.
	if !ip.IsLoopback() && (!ip.IsPrivate() || !slices.Contains(lan, ip.String())) {
		return ""
	}
	return netip.AddrPortFrom(ip, port).String()
}

func (c *Controller) WANStatus() (admin.WANStatus, error) {
	ctx, cancel := context.WithTimeout(c.ctx, 10*time.Second)
	defer cancel()
	status, err := c.client.WANStatus(ctx)
	if err != nil {
		return admin.WANStatus{}, errAdmin
	}
	return status, nil
}

func (c *Controller) UpdateWAN(w store.WANSettings) (admin.WANStatus, error) {
	if !store.ValidWANEndpoint(w.CustomEndpoint) {
		return admin.WANStatus{}, errors.New("invalidEndpoint")
	}
	ctx, cancel := context.WithTimeout(c.ctx, 10*time.Second)
	defer cancel()
	status, err := c.client.UpdateWAN(ctx, w)
	if err != nil {
		return admin.WANStatus{}, errAdmin
	}
	return status, nil
}

func (c *Controller) ListShares() ([]admin.Share, error) {
	var list []admin.Share
	err := c.call("share/list", nil, &list)
	return list, err
}

func validateSharePermissions(id string, perms files.Permissions) error {
	if !crypto.ValidID(id) {
		return errInvalidID
	}
	// Tagging needs a version obtained through another share operation.
	perms.Recycle = false
	if perms == (files.Permissions{}) {
		return errPermissions
	}
	return nil
}

func (c *Controller) AddShare(id, path string, perms files.Permissions) error {
	if err := validateSharePermissions(id, perms); err != nil {
		return err
	}
	if !filepath.IsAbs(path) || strings.HasPrefix(path, `\\`) {
		return errRoot
	}
	if err := c.call("share/add", admin.Share{ID: id, Path: path, Permissions: perms}, nil); err != nil {
		// Do not return arbitrary OS or database errors to the WebView.
		list, e := c.ListShares()
		if e != nil {
			return e
		}
		for _, s := range list {
			if s.ID == id {
				return errDuplicate
			}
		}
		return errRoot
	}
	return nil
}

func (c *Controller) UpdateShare(id string, perms files.Permissions) error {
	if err := validateSharePermissions(id, perms); err != nil {
		return err
	}
	return c.call("share/update", admin.ShareUpdate{ID: id, Permissions: perms}, nil)
}

func (c *Controller) RemoveShare(id string) error {
	return c.call("share/remove", admin.ID{ID: id}, nil)
}
func (c *Controller) ListDevices() ([]store.Device, error) {
	var list []store.Device
	err := c.call("devices", nil, &list)
	return list, err
}
func (c *Controller) RevokeDevice(id string) error { return c.call("revoke", admin.ID{ID: id}, nil) }

func (c *Controller) ListTrash() ([]admin.AdminTrashItem, error) {
	var items []admin.AdminTrashItem
	err := c.call("trash/list", nil, &items)
	return items, err
}

func (c *Controller) RestoreTrash(id string) error {
	return c.call("trash/restore", admin.ID{ID: id}, nil)
}

func (c *Controller) PruneTrash() (admin.PruneResult, error) {
	var result admin.PruneResult
	err := c.call("trash/prune", nil, &result)
	return result, err
}

func (c *Controller) RecycleTrash(ids []string) (admin.RecycleResult, error) {
	var result admin.RecycleResult
	// Shell review can take longer than an ordinary admin request, especially
	// when protecting a large file. Use the admin client's longer deadline.
	if len(ids) == 0 || c.client.Call(c.ctx, "trash/recycle-os", admin.RecycleRequest{IDs: ids}, &result) != nil {
		return admin.RecycleResult{}, errAdmin
	}
	return result, nil
}
