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
	"pane/daemon/internal/crypto"
	"pane/daemon/internal/files"
	"pane/daemon/internal/lifecycle"
	"pane/daemon/internal/netguard"
	"pane/daemon/internal/server"
	"pane/daemon/internal/store"
)

type Config struct {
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
	autostart              autostart
	cfg                    server.Config
	startupMu              sync.Mutex
	startup                startupReport
	running                atomic.Bool // publishes immutable host and client together
	started                chan struct{}
	host                   *server.Server
	client                 *admin.Client
	ctx                    context.Context
	cancel                 context.CancelFunc
	close                  func() error
	wg                     sync.WaitGroup
	pairAddr, businessAddr string
	mediaMu                sync.Mutex
	media                  MediaReadiness
	probes                 chan bool
	owner                  uintptr     // set on the UI thread before the bridge is enabled
	dialog                 *fileDialog // UI thread only, for shutdown during Show
	compare                chan struct{}
	pairMu                 sync.Mutex
	pending                *attempt
	state                  PairState
}

type MediaReadiness struct {
	FFmpeg      string   `json:"ffmpeg"`
	FFprobe     string   `json:"ffprobe"`
	Encoders    []string `json:"encoders"`
	Checking    bool     `json:"checking"`
	ExplicitDir string   `json:"explicitDir,omitempty"`
}

func (c *Controller) mediaStatus() MediaReadiness {
	c.mediaMu.Lock()
	defer c.mediaMu.Unlock()
	return c.media
}

func (c *Controller) checkMedia(refresh bool) MediaReadiness {
	c.mediaMu.Lock()
	defer c.mediaMu.Unlock()
	if !c.media.Checking && c.ctx.Err() == nil {
		c.media = MediaReadiness{FFmpeg: "checking", FFprobe: "checking", Checking: true, ExplicitDir: c.media.ExplicitDir}
		c.probes <- refresh
	}
	return c.media
}

// One worker owns all checks. Repeated clicks coalesce, and shutdown cancels
// the process jobs before the server or its WebView can be torn down.
func (c *Controller) probeMedia() {
	for {
		var refresh bool
		select {
		case <-c.ctx.Done():
			return
		case refresh = <-c.probes:
		}
		if refresh {
			// Retry discovery when the user has just installed the bundled
			// tools. An explicit directory stays pinned to the startup path.
			var discovered *string
			if c.mediaStatus().ExplicitDir == "" {
				dir, _ := mediaDir("", c.autostart.exe)
				discovered = &dir
			}
			c.host.RefreshMediaTools(c.ctx, discovered)
		}
		var versions sync.WaitGroup
		for _, program := range []string{"ffmpeg", "ffprobe"} {
			versions.Go(func() {
				ctx, cancel := context.WithTimeout(c.ctx, 3*time.Second)
				defer cancel()
				result := c.host.MediaToolStatus(ctx, program)
				c.mediaMu.Lock()
				defer c.mediaMu.Unlock()
				if program == "ffmpeg" {
					c.media.FFmpeg = result
				} else {
					c.media.FFprobe = result
				}
			})
		}
		versions.Wait()
		ctx, cancel := context.WithTimeout(c.ctx, 12*time.Second)
		var encoders []string
		if c.mediaStatus().FFmpeg == "ready" {
			encoders = c.host.ProbeRemoteEncoders(ctx)
		}
		cancel()
		c.mediaMu.Lock()
		c.media.Encoders = encoders
		c.media.Checking = false
		c.mediaMu.Unlock()
	}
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
	var partial string
	if filepath.IsAbs(exe) {
		root := filepath.Dir(exe)
		for _, dir := range []string{root, filepath.Join(root, "ffmpeg", "bin")} {
			if hasTools(dir) {
				return dir, true
			}
			if partial == "" {
				for _, name := range []string{"ffmpeg.exe", "ffprobe.exe"} {
					if f, err := os.Stat(filepath.Join(dir, name)); err == nil && f.Mode().IsRegular() {
						partial = dir
						break
					}
				}
			}
		}
	}
	_, e1 := exec.LookPath("ffmpeg.exe")
	_, e2 := exec.LookPath("ffprobe.exe")
	if e1 == nil && e2 == nil {
		return "", true
	}
	return partial, false
}

func Start(cfg Config) (*Controller, error) {
	if err := cfg.normalize(); err != nil {
		return nil, err
	}
	exe, _ := os.Executable()
	if cfg.openRunKey == nil {
		cfg.openRunKey = currentUserRunKey
	}
	dir, _ := mediaDir(cfg.FFmpegDir, exe)
	ctx, cancel := context.WithCancel(context.Background())
	c := &Controller{
		cfg: server.Config{DataDir: cfg.DataDir, MTLSAddr: cfg.MTLSAddr, PairAddr: cfg.PairAddr,
			AdminAddr: "127.0.0.1:0", DisableMDNS: cfg.DisableMDNS, FFmpegDir: dir},
		autostart: autostart{exe: exe, open: cfg.openRunKey},
		started:   make(chan struct{}), ctx: ctx, cancel: cancel,
		pairAddr: cfg.PairAddr, businessAddr: cfg.MTLSAddr,
		media: MediaReadiness{ExplicitDir: cfg.FFmpegDir}, probes: make(chan bool, 1),
		state: PairState{State: "idle"}, compare: make(chan struct{}, 1),
	}
	c.close = sync.OnceValue(func() error {
		cancel()
		c.startupMu.Lock()
		defer c.startupMu.Unlock()
		c.pairMu.Lock()
		c.reset("idle")
		c.pairMu.Unlock()
		c.wg.Wait()
		if !c.running.Load() {
			return nil
		}
		c.client.Close()
		if c.host.Close() != nil {
			return errShutdown
		}
		return nil
	})
	if err := c.startHost(); err != nil {
		cancel()
		return nil, err
	}
	return c, nil
}

type startupReport struct {
	Running     bool                     `json:"running"`
	Unavailable []store.UnavailableShare `json:"unavailable"`
	Review      string                   `json:"review,omitempty"`
}

// Called before publishing the controller, then only under startupMu. An
// unavailable share leaves the local recovery UI alive with no admin client.
func (c *Controller) startHost() error {
	c.startup = startupReport{}
	host, err := server.Start(c.cfg)
	if err != nil {
		var blocked *server.ShareStartupError
		if errors.As(err, &blocked) {
			c.startup = startupReport{Unavailable: blocked.Unavailable, Review: crypto.Nonce()}
			return nil
		}
		return errStart
	}
	client, err := admin.Dial(c.cfg.DataDir)
	if err != nil || c.ctx.Err() != nil {
		if client != nil {
			client.Close()
		}
		_ = host.Close()
		return errStart
	}
	c.host, c.client = host, client
	c.wg.Go(c.probeMedia)
	c.checkMedia(false)
	c.startup.Running = true
	c.running.Store(true)
	close(c.started)
	return nil
}

func (c *Controller) recoverStartup(r request) (startupReport, error) {
	c.startupMu.Lock()
	defer c.startupMu.Unlock()
	if r.Method == "startup.status" || r.Method == "startup.retry" && c.running.Load() {
		return c.startup, nil
	}
	if c.running.Load() || c.ctx.Err() != nil {
		return startupReport{}, errAdmin
	}
	if r.Method == "startup.forget" {
		i := slices.IndexFunc(c.startup.Unavailable, func(u store.UnavailableShare) bool { return u.ShareID == r.Target })
		if i < 0 || r.Digest == "" || r.Digest != c.startup.Review {
			return startupReport{}, errAdmin
		}
		if _, err := store.RepairShares(c.cfg.DataDir, &c.startup.Unavailable[i]); err != nil {
			return startupReport{}, errors.New("repairFailed")
		}
	}
	// Always rerun the entire startup, even when more roots were missing.
	// A different failure leaves only the retry action available.
	if err := c.startHost(); err != nil {
		return startupReport{}, nil
	}
	return c.startup, nil
}

func (c *Controller) Close() error { return c.close() }

func (c *Controller) call(method string, input, output any) error {
	if !c.running.Load() {
		return errAdmin
	}
	ctx, cancel := context.WithTimeout(c.ctx, 10*time.Second)
	defer cancel()
	if c.client.Call(ctx, method, input, output) != nil {
		return errAdmin
	}
	return nil
}

type Status struct {
	HostDeviceID       string                    `json:"hostDeviceId"`
	Fingerprint        string                    `json:"hostKeyFingerprint"`
	ShortFingerprint   string                    `json:"shortFingerprint"`
	PairPort           uint16                    `json:"pairPort"`
	MTLSPort           uint16                    `json:"mtlsPort"`
	LAN                []string                  `json:"lan"`
	LANHint            string                    `json:"lanHint"`
	BusinessAddress    string                    `json:"businessAddress"`
	PairedDevices      int                       `json:"pairedDevices"`
	ActiveShares       int                       `json:"activeShares"`
	TrashCount         int                       `json:"trashCount"`
	SunshineRunning    bool                      `json:"sunshineRunning"`
	RemoteControl      admin.RemoteControlStatus `json:"remoteControl"`
	ActiveConnections  int                       `json:"activeConnections"`
	MDNS               bool                      `json:"mdns"`
	Autostart          bool                      `json:"autostart"`
	AutostartAvailable bool                      `json:"autostartAvailable"`
	PowerLeases        int                       `json:"powerLeases"`
	Lifecycle          lifecycle.Diagnostic      `json:"lifecycle"`
	Netguard           string                    `json:"netguard"`
	Direct             bool                      `json:"direct"`
	Media              MediaReadiness            `json:"media"`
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
	s.Media = c.mediaStatus()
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
	if !c.running.Load() {
		return admin.WANStatus{}, errAdmin
	}
	ctx, cancel := context.WithTimeout(c.ctx, 10*time.Second)
	defer cancel()
	status, err := c.client.WANStatus(ctx)
	if err != nil {
		return admin.WANStatus{}, errAdmin
	}
	return status, nil
}

var errSignalSettings = errors.New("invalidSignal")

func (c *Controller) UpdateWAN(change admin.WANUpdate) (admin.WANStatus, error) {
	if !c.running.Load() {
		return admin.WANStatus{}, errAdmin
	}
	var w store.WANSettings
	change.Apply(&w)
	if !store.ValidWANEndpoint(w.CustomEndpoint) {
		return admin.WANStatus{}, errors.New("invalidEndpoint")
	}
	if !w.Valid() {
		return admin.WANStatus{}, errSignalSettings
	}
	ctx, cancel := context.WithTimeout(c.ctx, 10*time.Second)
	defer cancel()
	status, err := c.client.PatchWAN(ctx, change)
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

func (c *Controller) RecycleTrash(ids []string, refs map[string]string) (admin.RecycleResult, error) {
	var result admin.RecycleResult
	// Shell review can take longer than an ordinary admin request, especially
	// when protecting a large file. Use the admin client's longer deadline.
	if !c.running.Load() || len(ids) == 0 || c.client.Call(c.ctx, "trash/confirm", admin.RecycleRequest{IDs: ids, ReviewRefs: refs}, &result) != nil {
		return admin.RecycleResult{}, errAdmin
	}
	return result, nil
}
