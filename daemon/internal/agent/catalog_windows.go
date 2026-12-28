package agent

import (
	"context"
	"io"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"time"

	"pane/daemon/internal/crypto"
)

type WorkspaceInfo struct {
	WorkspaceID    string `json:"workspaceId"`
	Name           string `json:"name"`
	Repo           string `json:"repo"`
	Path           string `json:"path"`
	Branch         string `json:"branch"`
	Source         string `json:"source"`
	LastActivityAt string `json:"lastActivityAt"`
	selector       string
}

type ProviderInfo struct {
	ID              string      `json:"id"`
	Name            string      `json:"name"`
	Sources         []string    `json:"sources"`
	DefaultProvider bool        `json:"defaultProvider"`
	Models          []ModelInfo `json:"models"`
}

type ModelInfo struct {
	ID            string   `json:"id"`
	Label         string   `json:"label"`
	IsDefault     bool     `json:"isDefault"`
	DefaultEffort string   `json:"defaultEffort"`
	Efforts       []string `json:"efforts"`
}

type Dashboard struct {
	Sessions         []AgentSession  `json:"sessions"`
	PendingApprovals []Approval      `json:"pendingApprovals"`
	OrcaAvailable    bool            `json:"orcaAvailable"`
	Workspaces       []WorkspaceInfo `json:"workspaces"`
	Providers        []ProviderInfo  `json:"providers"`
}

var (
	providerSlug = regexp.MustCompile(`^[a-z0-9][a-z0-9_-]{0,31}$`)
	modelID      = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9._:/@+-]{0,127}$`)
	effortID     = regexp.MustCompile(`^[a-z][a-z0-9_-]{0,31}$`)
)

func validCreate(q CreateRequest) bool {
	if !providerSlug.MatchString(q.Provider) || q.Model != "" && !modelID.MatchString(q.Model) || q.Effort != "" && !effortID.MatchString(q.Effort) || len(q.WorkspaceID) > 140 {
		return false
	}
	switch q.PermissionMode {
	case "", "on-request", "workspace-write", "read-only":
	default:
		return false
	}
	if q.Source == "orca" {
		// Orca's launch command cannot override the configured permissions.
		return q.PermissionMode == "" && !strings.ContainsRune(q.Prompt, 0) && (q.Model != "" || q.Effort == "")
	}
	if q.Source != "" && q.Source != "direct" {
		return false
	}
	return q.Provider == Codex || q.Provider == Antigravity && (q.PermissionMode == "" || q.PermissionMode == "on-request")
}

func localWorkspace(path string) WorkspaceInfo {
	path = filepath.Clean(path)
	return WorkspaceInfo{WorkspaceID: "recent_" + crypto.SHA256([]byte(strings.ToLower(path))), Name: filepath.Base(path), Path: path, Source: "recent"}
}

func samePath(a, b string) bool { return strings.EqualFold(filepath.Clean(a), filepath.Clean(b)) }

func (w *WorkspaceInfo) fillGit() {
	if w.Branch == "" {
		w.Branch = gitBranch(w.Path)
	}
	if w.Repo == "" && w.Branch != "" {
		w.Repo = filepath.Base(w.Path)
	}
}

// Read just HEAD, including the gitdir indirection of a linked worktree.
func gitBranch(path string) string {
	read := func(name string) string {
		if !filepath.IsAbs(name) || len(filepath.VolumeName(name)) != 2 {
			return ""
		}
		info, err := os.Lstat(name)
		if err != nil || !info.Mode().IsRegular() || info.Size() > 4096 {
			return ""
		}
		f, err := os.Open(name)
		if err != nil {
			return ""
		}
		defer f.Close()
		b, _ := io.ReadAll(io.LimitReader(f, 4096))
		return strings.TrimSpace(string(b))
	}
	git := filepath.Join(path, ".git")
	if dir, ok := strings.CutPrefix(read(git), "gitdir: "); ok {
		if !filepath.IsAbs(dir) {
			dir = filepath.Join(path, dir)
		}
		git = dir
	}
	branch, ok := strings.CutPrefix(read(filepath.Join(git, "HEAD")), "ref: refs/heads/")
	if !ok || strings.ContainsAny(branch, "\r\n") {
		return ""
	}
	return branch
}

func (m *Manager) localWorkspaces() []WorkspaceInfo {
	var list []WorkspaceInfo
	if m.opts.Shares != nil {
		list = m.opts.Shares()
	}
	m.mu.Lock()
	var recent []AgentSession
	for _, s := range m.sessions {
		recent = append(recent, s.AgentSession)
	}
	m.mu.Unlock()
	newestFirst(recent)
	for _, s := range recent {
		w := localWorkspace(s.CWD)
		w.Repo = s.RepoName
		w.LastActivityAt = s.UpdatedAt.Format(time.RFC3339Nano)
		list = append(list, w)
	}
	return list
}

func (m *Manager) resolveWorkspace(ctx context.Context, q *CreateRequest) (WorkspaceInfo, error) {
	var choices []WorkspaceInfo
	if q.Source == "orca" || strings.HasPrefix(q.WorkspaceID, "orca_wt_") {
		view := m.orca.view(ctx)
		if !view.available {
			return WorkspaceInfo{}, ErrUnavailable
		}
		if q.Source == "orca" && !slices.ContainsFunc(view.providers, func(p ProviderInfo) bool { return p.ID == q.Provider }) {
			return WorkspaceInfo{}, crypto.ErrWire
		}
		choices = append(choices, view.workspaces...)
	}
	choices = append(choices, m.localWorkspaces()...)
	for _, w := range choices {
		if q.WorkspaceID != "" && w.WorkspaceID == q.WorkspaceID {
			if q.CWD != "" && !samePath(q.CWD, w.Path) {
				return WorkspaceInfo{}, crypto.ErrWire
			}
			q.CWD = w.Path
			return w, nil
		}
		if q.WorkspaceID == "" && q.CWD != "" && samePath(w.Path, q.CWD) {
			return w, nil
		}
	}
	if q.WorkspaceID != "" || q.Source == "orca" && q.CWD == "" {
		return WorkspaceInfo{}, crypto.ErrWire
	}
	return WorkspaceInfo{}, nil
}

func (m *Manager) Dashboard(ctx context.Context) Dashboard {
	view := m.orca.view(ctx)
	sessions, pending := m.localSessions()
	d := Dashboard{Sessions: sessions, PendingApprovals: pending, OrcaAvailable: view.available, Workspaces: []WorkspaceInfo{}, Providers: []ProviderInfo{}}
	d.Sessions = append(d.Sessions, view.sessions...)
	newestFirst(d.Sessions)
	seen := map[string]int{}
	for _, w := range append(slices.Clone(view.workspaces), m.localWorkspaces()...) {
		key := strings.ToLower(filepath.Clean(w.Path))
		if i, ok := seen[key]; ok {
			existing := &d.Workspaces[i]
			if existing.LastActivityAt == "" {
				existing.LastActivityAt = w.LastActivityAt
			}
			continue
		}
		w.fillGit()
		seen[key] = len(d.Workspaces)
		d.Workspaces = append(d.Workspaces, w)
	}
	d.Providers = append(d.Providers, view.providers...)
	for _, direct := range []ProviderInfo{{ID: Codex, Name: "Codex"}, {ID: Antigravity, Name: "Antigravity"}} {
		if i := slices.IndexFunc(d.Providers, func(p ProviderInfo) bool { return p.ID == direct.ID }); i >= 0 {
			d.Providers[i].Sources = []string{"direct", "orca"}
		} else {
			direct.Sources = []string{"direct"}
			direct.Models = []ModelInfo{}
			direct.DefaultProvider = direct.ID == Codex && len(view.providers) == 0
			d.Providers = append(d.Providers, direct)
		}
	}
	return d
}
