package agent

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	"golang.org/x/sys/windows"
	"pane/daemon/internal/crypto"
	"pane/daemon/internal/winjob"
)

const orcaLimit = 4 << 20

type cliBuffer struct {
	data   bytes.Buffer
	limit  int
	cancel context.CancelFunc
}

func (w *cliBuffer) Write(p []byte) (int, error) {
	if len(p) > w.limit-w.data.Len() {
		w.cancel()
		return 0, io.ErrShortWrite
	}
	return w.data.Write(p)
}

// Preserve JSON error envelopes even on nonzero exit. Never merge stderr
// into the protocol or expose diagnostics to a paired client.
func runOrca(ctx context.Context, bin string, args ...string) ([]byte, error) {
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	if ctx.Err() != nil {
		return nil, ctx.Err()
	}
	cmd := exec.Command(bin, args...)
	out := &cliBuffer{limit: orcaLimit, cancel: cancel}
	cmd.Stdout, cmd.Stderr = out, &cliBuffer{limit: 64 << 10, cancel: cancel}
	cmd.WaitDelay = time.Second
	job, err := winjob.Start(cmd)
	if err != nil {
		return nil, err
	}
	terminate := sync.OnceFunc(func() { winjob.Terminate(job); _ = windows.CloseHandle(job) })
	stop := context.AfterFunc(ctx, terminate)
	err = cmd.Wait()
	stop()
	terminate()
	if ctx.Err() != nil {
		return nil, ctx.Err()
	}
	return out.data.Bytes(), err
}

func orcaPath() string {
	for _, path := range []string{os.Getenv("ORCA_CLI_COMMAND"), filepath.Join(os.Getenv("LOCALAPPDATA"), "Programs", "Orca", "resources", "bin", "orca.exe"), `D:\Agent\Orca\app\resources\bin\orca.exe`} {
		if filepath.IsAbs(path) && strings.EqualFold(filepath.Ext(path), ".exe") {
			if st, err := os.Stat(path); err == nil && st.Mode().IsRegular() {
				return path
			}
		}
	}
	p, err := exec.LookPath("orca.exe")
	if err != nil {
		return ""
	}
	return p
}

type orcaView struct {
	available  bool
	providers  []ProviderInfo
	workspaces []WorkspaceInfo
	sessions   []AgentSession
}

type orcaBridge struct {
	manager             *Manager
	run                 Runner
	bin                 string
	slots               chan struct{}
	mu                  sync.Mutex
	cached              orcaView
	next, check, models time.Time
	loading             chan struct{}
}

func newOrcaBridge(m *Manager, o Options) *orcaBridge {
	b := &orcaBridge{manager: m, run: o.OrcaRunner, bin: o.OrcaBin, slots: make(chan struct{}, 6)}
	if b.run == nil {
		b.run = runOrca
	} else if b.bin == "" {
		b.bin = "orca.exe"
	}
	return b
}

var errReplayOnly = errors.New("Orca only accepts existing receipt IDs")

func (b *orcaBridge) call(ctx context.Context, target any, args ...string) error {
	ctx, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()
	detach := context.AfterFunc(b.manager.ctx, cancel)
	defer detach()
	select {
	case b.slots <- struct{}{}:
		defer func() { <-b.slots }()
	case <-ctx.Done():
		return ErrUnavailable
	}
	bin := b.bin
	if bin == "" {
		bin = orcaPath()
	}
	if bin == "" || ctx.Err() != nil || b.manager.ctx.Err() != nil {
		return ErrUnavailable
	}
	raw, err := b.run(ctx, bin, append(args, "--json")...)
	var envelope struct {
		OK     *bool
		Result json.RawMessage
		Error  struct {
			Code, Message string
			Data          struct {
				Reason         string
				EffectsApplied *bool
			}
		}
	}
	if ctx.Err() != nil || len(raw) > orcaLimit || json.Unmarshal(raw, &envelope) != nil {
		return ErrUnavailable
	}
	if envelope.OK != nil && !*envelope.OK {
		e := envelope.Error
		if e.Code == "retry_not_replayable" && e.Data.Reason == "receipt_absent" && e.Data.EffectsApplied != nil && !*e.Data.EffectsApplied ||
			e.Code == "invalid_argument" && strings.HasPrefix(e.Message, "--retry-request must be the UUID") {
			return errReplayOnly
		}
		if e.Code == "agent_unknown" {
			return ErrSessionUnknown
		}
		return ErrUnavailable
	}
	if err != nil || len(envelope.Result) == 0 || string(envelope.Result) == "null" || json.Unmarshal(envelope.Result, target) != nil {
		return ErrUnavailable
	}
	return nil
}

func (b *orcaBridge) local(ctx context.Context, target any, args ...string) error {
	return b.call(ctx, target, append(args, "--environment", "local")...)
}

// One refresh per manager, including cold concurrent requests. Catalogs
// are immutable after publication. Never wait on a slow model provider.
func (b *orcaBridge) view(ctx context.Context) orcaView {
	b.mu.Lock()
	if time.Now().Before(b.next) {
		v := b.cached
		b.mu.Unlock()
		return v
	}
	if b.loading == nil {
		m := b.manager
		m.mu.Lock()
		if m.ctx.Err() == nil {
			b.loading = make(chan struct{})
			m.workers.Go(b.refresh)
		}
		m.mu.Unlock()
	}
	done := b.loading
	// A warm overview and live transcript reads can use the last complete
	// inventory while the next snapshot is fetched in the background.
	if b.cached.available && time.Now().Before(b.check) {
		v := b.cached
		b.mu.Unlock()
		return v
	}
	b.mu.Unlock()
	select {
	case <-done:
	case <-ctx.Done():
	case <-b.manager.ctx.Done():
	case <-time.After(2200 * time.Millisecond):
	}
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.cached
}

func (b *orcaBridge) refresh() {
	b.mu.Lock()
	v := b.cached
	check, models := time.Now().After(b.check), time.Now().After(b.models)
	b.mu.Unlock()
	ctx, cancel := context.WithTimeout(b.manager.ctx, 4500*time.Millisecond)
	defer cancel()
	if check {
		var status struct {
			App     struct{ Running *bool }
			Runtime struct{ Reachable *bool }
		}
		v.available = b.local(ctx, &status, "status") == nil && (status.App.Running == nil || *status.App.Running) && (status.Runtime.Reachable == nil || *status.Runtime.Reachable)
	}
	var agents []orcaAgent
	if v.available {
		var wg sync.WaitGroup
		wg.Go(func() { v.workspaces = b.worktrees(ctx) })
		wg.Go(func() { agents = b.list(ctx) })
		if models || len(v.providers) == 0 {
			wg.Go(func() { v.providers = b.installed(ctx) })
		}
		wg.Wait()
		v.sessions = mapAgents(agents, v.workspaces)
	} else {
		v = orcaView{}
	}
	b.mu.Lock()
	// agent list can omit both launch settings. Merge at publication so a
	// launch or send that completed during the fetch is also considered.
	if len(v.sessions) > 0 {
		known := make(map[string]AgentSession, len(b.cached.sessions))
		for _, old := range b.cached.sessions {
			known[old.SessionID] = old
		}
		for i := range v.sessions {
			v.sessions[i].keepSelection(known[v.sessions[i].SessionID])
		}
	}
	if !models && v.available && len(b.cached.providers) > 0 {
		// A model worker may have published while list was in flight.
		v.providers = b.cached.providers
	}
	if check {
		b.check = time.Now().Add(15 * time.Second)
	}
	b.next = time.Now().Add(3 * time.Second)
	if !v.available {
		b.next = b.check
		b.models = time.Time{}
	}
	fetch := models && len(v.providers) > 0
	if fetch {
		b.models = time.Now().Add(5 * time.Minute)
	}
	b.cached = v
	close(b.loading)
	b.loading = nil
	b.mu.Unlock()
	if fetch {
		// Two workers, independently timed and cancelled on manager shutdown.
		var wg sync.WaitGroup
		for n := range 2 {
			wg.Go(func() {
				for i := n; i < len(v.providers) && b.manager.ctx.Err() == nil; i += 2 {
					id := v.providers[i].ID
					models := b.catalog(id)
					b.mu.Lock()
					p := slices.Clone(b.cached.providers)
					if i < len(p) && p[i].ID == id {
						p[i].Models = models
						b.cached.providers = p
					}
					b.mu.Unlock()
				}
			})
		}
		wg.Wait()
	}
}

func (s *AgentSession) keepSelection(previous AgentSession) {
	s.Model = first(s.Model, previous.Model)
	s.Effort = first(s.Effort, previous.Effort)
}

type orcaTime struct{ time.Time }

func (t *orcaTime) UnmarshalJSON(raw []byte) error {
	if ms, err := strconv.ParseInt(string(raw), 10, 64); err == nil && ms > 0 && ms < 253402300800000 {
		t.Time = time.UnixMilli(ms).UTC()
	} else if ts, err := time.Parse(time.RFC3339Nano, strings.Trim(string(raw), "\"")); err == nil {
		t.Time = ts.UTC()
	}
	return nil
}

func (b *orcaBridge) worktrees(ctx context.Context) []WorkspaceInfo {
	var result struct {
		Worktrees []struct {
			ID, DisplayName, Name, Repo, RepoName, Path, Branch, HostID string
			Git                                                         struct{ Branch string }
			LastActivityAt                                              orcaTime
			IsArchived                                                  bool
		}
	}
	if b.local(ctx, &result, "worktree", "list") != nil {
		return nil
	}
	var list []WorkspaceInfo
	for _, w := range result.Worktrees {
		if w.ID == "" || w.IsArchived || w.HostID != "" && w.HostID != "local" || !filepath.IsAbs(w.Path) || len(filepath.VolumeName(w.Path)) != 2 {
			continue
		}
		path := filepath.Clean(w.Path)
		entry := WorkspaceInfo{WorkspaceID: "orca_wt_" + crypto.SHA256([]byte(w.ID)), Name: first(w.DisplayName, w.Name, filepath.Base(path)), Repo: first(w.Repo, w.RepoName), Path: path, Branch: strings.TrimPrefix(first(w.Branch, w.Git.Branch), "refs/heads/"), Source: "orca", selector: "id:" + w.ID}
		if !w.LastActivityAt.IsZero() {
			entry.LastActivityAt = w.LastActivityAt.Format(time.RFC3339Nano)
		}
		list = append(list, entry)
	}
	return list
}

func (b *orcaBridge) installed(ctx context.Context) []ProviderInfo {
	var result struct {
		Agents []struct {
			ID, Name string
			Default  bool
		}
	}
	if b.local(ctx, &result, "agent", "installed") != nil {
		return nil
	}
	var list []ProviderInfo
	for _, a := range result.Agents {
		if providerSlug.MatchString(a.ID) && len(list) < 64 {
			list = append(list, ProviderInfo{ID: a.ID, Name: first(a.Name, a.ID), DefaultProvider: a.Default, Sources: []string{"orca"}, Models: []ModelInfo{}})
		}
	}
	return list
}

func (b *orcaBridge) catalog(id string) []ModelInfo {
	var result struct {
		Models []struct {
			ID, Label, DefaultEffort string
			IsDefault                bool
			Efforts                  []json.RawMessage
		}
	}
	list := []ModelInfo{}
	if b.call(b.manager.ctx, &result, "agent", "models", "--environment", "local", "--agent", id) != nil {
		return list
	}
	for _, m := range result.Models {
		if !modelID.MatchString(m.ID) {
			continue
		}
		entry := ModelInfo{ID: m.ID, Label: first(m.Label, m.ID), DefaultEffort: m.DefaultEffort, IsDefault: m.IsDefault, Efforts: []string{}}
		for _, raw := range m.Efforts {
			var effort struct{ Value string }
			if json.Unmarshal(raw, &effort) != nil {
				_ = json.Unmarshal(raw, &effort.Value)
			}
			if effortID.MatchString(effort.Value) {
				entry.Efforts = append(entry.Efforts, effort.Value)
			}
		}
		list = append(list, entry)
	}
	return list
}

type orcaAgent struct {
	OrcaSessionID, Kind, Agent, State, WorktreeID, Workspace, Repo, Title, LastAssistantMessage, HostID, Model, Effort, CWD string
	UpdatedAt, CreatedAt                                                                                                    orcaTime
}

func (b *orcaBridge) list(ctx context.Context) []orcaAgent {
	var result struct{ Agents []orcaAgent }
	if b.local(ctx, &result, "agent", "list") != nil {
		return nil
	}
	return result.Agents
}

func agentState(state string) string {
	switch state {
	case "idle", "running", "waiting_approval", "awaiting_approval", "completed", "interrupting", "interrupted", "failed", "stopped", "working", "blocked", "waiting", "done":
		return state
	default:
		return "idle"
	}
}

func mapAgents(agents []orcaAgent, workspaces []WorkspaceInfo) []AgentSession {
	byID := make(map[string]*WorkspaceInfo)
	for i, w := range workspaces {
		byID[w.selector] = &workspaces[i]
	}
	var sessions []AgentSession
	for _, a := range agents {
		id := "orca_" + a.OrcaSessionID
		if !crypto.ValidID(id) || a.OrcaSessionID == "" || !providerSlug.MatchString(a.Agent) || a.HostID != "" && a.HostID != "local" || (a.Kind != "chat" && a.Kind != "terminal") {
			continue
		}
		chat := a.Kind == "chat"
		s := AgentSession{SessionID: id, Provider: a.Agent, Title: first(a.Title, a.Agent), CWD: a.CWD, WorkspaceName: a.Workspace, RepoName: a.Repo, Status: agentState(a.State), Source: "orca_" + a.Kind, Writable: chat, CanSendNow: chat, CreatedAt: a.CreatedAt.Time, UpdatedAt: a.UpdatedAt.Time, LastPreview: preview(a.LastAssistantMessage), Model: a.Model, Effort: a.Effort}
		if s.CreatedAt.IsZero() {
			s.CreatedAt = s.UpdatedAt
		}
		if w := byID["id:"+a.WorktreeID]; w != nil {
			w.Repo = first(w.Repo, a.Repo)
			s.WorkspaceID, s.CWD, s.Branch = w.WorkspaceID, w.Path, w.Branch
			s.WorkspaceName, s.RepoName = first(a.Workspace, w.Name), first(a.Repo, w.Repo)
		}
		sessions = append(sessions, s)
	}
	return sessions
}
