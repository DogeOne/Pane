// Package updater implements user-initiated, local-only Pane updates.
package updater

import (
	"context"
	"encoding/json/v2"
	"errors"
	"fmt"
	"net/http"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"time"

	"pane/daemon/internal/version"
)

// Status is the entire public surface of a check. Paths, download URLs and
// redirect query strings are kept out of the admin API and WebView.
type Status struct {
	CurrentVersion   string `json:"currentVersion"`
	State            string `json:"state"`
	AvailableVersion string `json:"availableVersion,omitempty"`
	Notes            string `json:"notes,omitempty"`
	Variant          string `json:"variant,omitempty"`
	Installed        bool   `json:"installed"`
	DownloadedBytes  int64  `json:"downloadedBytes"`
	TotalBytes       int64  `json:"totalBytes"`
	Error            string `json:"error,omitempty"`
}

type asset struct {
	Name string `json:"name"`
	URL  string `json:"browser_download_url"`
	Size int64  `json:"size"`
}

type release struct {
	Tag        string  `json:"tag_name"`
	Body       string  `json:"body"`
	Draft      bool    `json:"draft"`
	Prerelease bool    `json:"prerelease"`
	Assets     []asset `json:"assets"`
}

type plan struct {
	setup, manifest     asset
	version, installDir string
}

type config struct {
	base                         string // empty in production, loopback origin in tests
	client                       *http.Client
	executable, registered, path func() string
	tempRoot                     func() string
	verify                       func(string, string) error
	launch                       func(string, ...string) error
}

type Manager struct {
	cfg     config
	mu      sync.Mutex
	status  Status
	next    plan
	cancel  context.CancelFunc
	closed  bool
	workers sync.WaitGroup
}

func New() *Manager {
	return newManager(version.Version, config{
		executable: func() string { exe, _ := os.Executable(); return exe },
		registered: installLocation,
		path:       func() string { return os.Getenv("PATH") },
		tempRoot: func() string {
			root := os.Getenv("LOCALAPPDATA")
			if !filepath.IsAbs(root) {
				return ""
			}
			return filepath.Join(root, "Temp", "PaneUpdate")
		},
		client: systemClient(),
		verify: verifyPE,
		launch: launchInstaller,
	})
}

func newManager(current string, cfg config) *Manager {
	return &Manager{cfg: cfg, status: Status{CurrentVersion: current, State: "idle"}}
}

func (m *Manager) Close() {
	m.mu.Lock()
	m.closed = true
	if m.cancel != nil {
		m.cancel()
	}
	m.mu.Unlock()
	m.workers.Wait()
	m.cfg.client.CloseIdleConnections()
}

func (m *Manager) Status() Status {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.status
}

var errState = errors.New("updater unavailable in current state")

// Check and Install return immediately. A single worker owns the selected
// release through verification and launch, independent of the caller's RPC.
func (m *Manager) Check() (Status, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.closed || m.cancel != nil {
		return m.status, errState
	}
	m.status = Status{CurrentVersion: m.status.CurrentVersion, State: "checking"}
	m.next = plan{}
	current := m.status.CurrentVersion
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	m.cancel = cancel
	m.workers.Go(func() {
		defer cancel()
		next, notes, variant, err := m.cfg.check(ctx, current)
		m.mu.Lock()
		defer m.mu.Unlock()
		m.cancel = nil
		switch {
		case err != nil:
			m.status.State = "failed"
			m.status.Error = "checkFailed"
		case next.version == "":
			m.status.State = "current"
		default:
			m.next = next
			m.status.State = "available"
			m.status.AvailableVersion = next.version
			m.status.Installed = next.installDir != ""
			m.status.Notes = notes
			m.status.Variant = variant
			m.status.TotalBytes = next.setup.Size
		}
	})
	return m.status, nil
}

func (m *Manager) Install() (Status, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.closed || m.cancel != nil || m.status.State != "available" {
		return m.status, errState
	}
	next := m.next
	m.status.State = "downloading"
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Minute)
	m.cancel = cancel
	m.workers.Go(func() {
		defer cancel()
		err := m.cfg.install(ctx, next, func(done, total int64) {
			m.mu.Lock()
			m.status.DownloadedBytes, m.status.TotalBytes = done, total
			m.mu.Unlock()
		})
		m.mu.Lock()
		defer m.mu.Unlock()
		m.cancel = nil
		m.status.State = "launched"
		if err != nil {
			m.status.State = "failed"
			switch {
			case errors.Is(err, errIntegrity):
				m.status.Error = "verificationFailed"
			case errors.Is(err, errLaunch):
				m.status.Error = "launchFailed"
			default:
				m.status.Error = "downloadFailed"
			}
		}
	})
	return m.status, nil
}

// Pane's version resource stores each numeric component as a WORD.
func parseVersion(raw string) ([3]uint16, bool) {
	var v [3]uint16
	parts := strings.Split(strings.TrimPrefix(raw, "v"), ".")
	if len(parts) != 3 {
		return v, false
	}
	for i, s := range parts {
		n, err := strconv.ParseUint(s, 10, 16)
		if err != nil || strconv.FormatUint(n, 10) != s {
			return v, false
		}
		v[i] = uint16(n)
	}
	return v, true
}

func newer(tag, current string) (bool, error) {
	v, ok := parseVersion(tag)
	if !ok {
		return false, errIntegrity
	}
	if current == "dev" {
		return true, nil
	}
	old, ok := parseVersion(current)
	if !ok {
		return false, errIntegrity
	}
	for i := range v {
		if v[i] != old[i] {
			return v[i] > old[i], nil
		}
	}
	return false, nil
}

func (c config) check(ctx context.Context, current string) (plan, string, string, error) {
	var r release
	var p plan
	raw, err := c.fetch(ctx, c.apiURL(), true, 2<<20)
	if err != nil {
		var status httpStatusError
		if errors.As(err, &status) && (status.code == http.StatusForbidden || status.code == http.StatusTooManyRequests) {
			return c.checkViaWeb(ctx, current)
		}
		return p, "", "", errIntegrity
	}
	if json.Unmarshal(raw, &r) != nil {
		return p, "", "", errIntegrity
	}
	if r.Draft || r.Prerelease || strings.Contains(r.Tag, "-") {
		return p, "", "", nil
	}
	if ok, err := newer(r.Tag, current); !ok {
		return p, "", "", err
	}
	assets := make(map[string]asset)
	for _, a := range r.Assets {
		if _, exists := assets[a.Name]; exists {
			return p, "", "", errIntegrity
		}
		assets[a.Name] = a
	}
	return c.selectPlan(r.Tag, assets, r.Body)
}

func (c config) checkViaWeb(ctx context.Context, current string) (plan, string, string, error) {
	var p plan
	tag, err := c.latestTagViaWeb(ctx)
	if err != nil {
		return p, "", "", err
	}
	if strings.Contains(tag, "-") {
		return p, "", "", nil
	}
	if ok, err := newer(tag, current); !ok {
		return p, "", "", err
	}
	sumsURL := c.webDownloadURL(tag, "SHA256SUMS.txt")
	raw, err := c.fetch(ctx, sumsURL, false, maxManifest)
	if err != nil {
		return p, "", "", err
	}
	entries, err := manifestAssets(raw)
	if err != nil {
		return p, "", "", err
	}
	assets := make(map[string]asset, len(entries)+1)
	assets["SHA256SUMS.txt"] = asset{Name: "SHA256SUMS.txt", URL: sumsURL, Size: int64(len(raw))}
	for name, size := range entries {
		assets[name] = asset{Name: name, URL: c.webDownloadURL(tag, name), Size: size}
	}
	return c.selectPlan(tag, assets, "")
}

func (c config) selectPlan(tag string, assets map[string]asset, body string) (plan, string, string, error) {
	var p plan
	p.version = strings.TrimPrefix(tag, "v")
	exe := c.executable()
	if !filepath.IsAbs(exe) {
		return p, "", "", errIntegrity
	}
	dir := filepath.Dir(exe)
	if strings.EqualFold(filepath.Base(exe), "Pane.exe") && strings.EqualFold(filepath.Clean(c.registered()), dir) {
		p.installDir = dir
	}
	stem := fmt.Sprintf("Pane-Setup-v%s-windows-amd64", p.version)
	variant := "Slim"
	p.setup = assets[stem+".exe"]
	if full, ok := assets[stem+"-full.exe"]; ok && !hasTools(dir, c.path()) {
		p.setup = full
		variant = "Full"
	}
	p.manifest = assets["SHA256SUMS.txt"]
	if p.setup.Size < 0 || p.setup.Size > maxSetup || p.manifest.Size < 0 || p.manifest.Size > maxManifest {
		return p, "", "", errIntegrity
	}
	for _, a := range []asset{p.setup, p.manifest} {
		if !c.validAsset(a, tag) {
			return p, "", "", errIntegrity
		}
	}
	summary := []rune(strings.TrimSpace(body))
	if len(summary) > 1200 {
		summary = append(summary[:1200], '…')
	}
	return p, string(summary), variant, nil
}

func hasTools(dir, path string) bool {
	for _, d := range append([]string{dir, filepath.Join(dir, "ffmpeg", "bin")}, filepath.SplitList(path)...) {
		if filepath.IsAbs(d) && openable(filepath.Join(d, "ffmpeg.exe")) && openable(filepath.Join(d, "ffprobe.exe")) {
			return true
		}
	}
	return false
}

func openable(name string) bool {
	f, err := os.Open(name)
	if err != nil {
		return false
	}
	defer f.Close()
	info, err := f.Stat()
	return err == nil && info.Mode().IsRegular()
}
