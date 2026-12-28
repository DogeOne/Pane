package agent

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"time"

	"pane/daemon/internal/crypto"
	"pane/daemon/internal/events"
	"pane/daemon/internal/files"
	"pane/daemon/internal/idempotency"
)

var (
	ErrReadOnlySession = errors.New("read-only session")
	ErrSessionUnknown  = errors.New("unknown session")
	ErrApprovalClosed  = errors.New("approval closed")
	ErrConflict        = errors.New("agent operation conflict")
	ErrUnavailable     = errors.New("agent unavailable")
	ErrCapacity        = errors.New("agent capacity reached")
)

const (
	ApprovalRequired = "approval_required"
	TurnCompleted    = "turn_completed"
	TurnFailed       = "turn_failed"
	maxSessions      = 8
	idleLimit        = 30 * time.Minute
	turnLimit        = time.Hour
)

type AgentSession struct {
	SessionID      string    `json:"sessionId"`
	Provider       string    `json:"provider"`
	Title          string    `json:"title"`
	CWD            string    `json:"cwd"`
	Status         string    `json:"status"`
	CreatedAt      time.Time `json:"createdAt"`
	UpdatedAt      time.Time `json:"updatedAt"`
	Writable       bool      `json:"writable"`
	Source         string    `json:"source"`
	WorkspaceID    string    `json:"workspaceId"`
	WorkspaceName  string    `json:"workspaceName"`
	RepoName       string    `json:"repoName"`
	Branch         string    `json:"branch"`
	Model          string    `json:"model"`
	Effort         string    `json:"effort"`
	PermissionMode string    `json:"permissionMode"`
	LastPreview    string    `json:"lastPreview"`
	Resumable      bool      `json:"resumable"`
	CanInterrupt   bool      `json:"canInterrupt"`
	CanSendNow     bool      `json:"canSendNow"`
}

type Message struct {
	Kind      string    `json:"kind"`
	Title     string    `json:"title"`
	Status    string    `json:"status"`
	Diff      string    `json:"diff"`
	ID        string    `json:"id"`
	Role      string    `json:"role"`
	Text      string    `json:"text"`
	CreatedAt time.Time `json:"createdAt"`
}

type Detail struct {
	Session          AgentSession `json:"session"`
	Messages         []Message    `json:"messages"`
	PendingApprovals []Approval   `json:"pendingApprovals"`
}

type CreateRequest struct {
	Source         string `json:"source,omitempty"`
	WorkspaceID    string `json:"workspaceId,omitempty"`
	Model          string `json:"model,omitempty"`
	Effort         string `json:"effort,omitempty"`
	PermissionMode string `json:"permissionMode,omitempty"`
	Provider       string `json:"provider"`
	Title          string `json:"title"`
	CWD            string `json:"cwd"`
	Prompt         string `json:"prompt"`
	IdempotencyKey string `json:"idempotencyKey"`
}

type SendRequest struct {
	Now            bool   `json:"now,omitzero"`
	SessionID      string `json:"sessionId"`
	Message        string `json:"message"`
	IdempotencyKey string `json:"idempotencyKey"`
}

type Options struct {
	OrcaRunner  Runner
	OrcaBin     string
	Shares      func() []WorkspaceInfo
	DataDir     string
	Ledger      *idempotency.Ledger // borrowed from the host, if provided
	DefaultDir  func() (string, error)
	Command     Command
	Discover    func() []AgentSession
	OnEvent     func(events.Event)
	ApprovalTTL time.Duration
}

type Manager struct {
	orca     *orcaBridge
	history  *history
	watchers map[string]map[chan struct{}]struct{}
	opts     Options
	ctx      context.Context
	cancel   context.CancelFunc
	workers  sync.WaitGroup
	ledger   *idempotency.Ledger

	// Serializes admission with Close and all state transitions, including
	// approval claims. Never held across child I/O or callbacks.
	mu          sync.Mutex
	active      int
	sessions    map[string]*managed
	pending     map[string]*pending
	inflight    map[retryKey]chan struct{}
	discovered  map[string]AgentSession
	discoveryMu sync.Mutex
	refreshAt   time.Time
}

type managed struct {
	dirty, resuming bool
	AgentSession
	manager          *Manager
	ctx              context.Context
	cancel           context.CancelFunc
	out              chan object
	instance, remote string
	turn, remoteTurn string
	patches          map[patchKey]filePatch
	requestID        int
	deadline         time.Time
	messages         []Message
	bytes            int
}

func NewManager(o Options) *Manager {
	if o.Command == nil {
		o.Command = localCommand
	}
	if o.DefaultDir == nil {
		o.DefaultDir = os.UserHomeDir
	}
	if o.Discover == nil {
		o.Discover = discover
	}
	if o.ApprovalTTL <= 0 {
		o.ApprovalTTL = 5 * time.Minute
	}
	ctx, cancel := context.WithCancel(context.Background())
	m := &Manager{opts: o, ctx: ctx, cancel: cancel, sessions: make(map[string]*managed), pending: make(map[string]*pending), inflight: make(map[retryKey]chan struct{}), ledger: o.Ledger}
	// Standalone managers own the same exclusive ledger as a normal host.
	// If opening it fails, leave writes disabled. Never fall back to memory.
	if m.ledger == nil && o.DataDir != "" {
		m.ledger, _ = idempotency.Open(filepath.Join(o.DataDir, "operations.db"))
	}
	m.watchers = make(map[string]map[chan struct{}]struct{})
	m.orca = newOrcaBridge(m, o)
	if m.ledger != nil && o.DataDir != "" {
		m.history = m.openHistory(filepath.Join(o.DataDir, "agent_history.db"))
	}
	m.workers.Go(m.sweep)
	return m
}

func (m *Manager) Close() {
	m.mu.Lock()
	m.cancel()
	m.mu.Unlock()
	m.workers.Wait()
	if m.history != nil {
		m.history.close()
	}
	if m.opts.Ledger == nil && m.ledger != nil {
		_ = m.ledger.Close()
	}
}

func (m *Manager) sweep() {
	tick := time.NewTicker(300 * time.Millisecond)
	defer tick.Stop()
	for {
		select {
		case <-m.ctx.Done():
			return
		case now := <-tick.C:
			m.mu.Lock()
			for _, s := range m.sessions {
				if s.Writable && !now.Before(s.deadline) {
					s.cancel()
				}
			}
			for id, a := range m.pending {
				if !now.Before(a.ExpiresAt) {
					m.answer(id, false)
				}
			}
			m.mu.Unlock()
			m.flushHistory()
		}
	}
}

func (m *Manager) emit(e *events.Event) {
	if e != nil && m.opts.OnEvent != nil {
		m.opts.OnEvent(*e)
	}
}

func (m *Manager) Create(ctx context.Context, device string, q CreateRequest) (AgentSession, error) {
	if !validCreate(q) || len(q.Title) > 512 || len(q.Prompt) > 64<<10 || len(q.CWD) > 32767 {
		return AgentSession{}, crypto.ErrWire
	}
	args := object{"cwd": q.CWD, "title": q.Title, "prompt": q.Prompt}
	for key, v := range map[string]string{"source": q.Source, "workspaceId": q.WorkspaceID, "model": q.Model, "effort": q.Effort, "permissionMode": q.PermissionMode} {
		if v != "" {
			args[key] = v
		}
	}
	body := idempotency.Body{Target: q.Provider, Arguments: args}
	var workspace WorkspaceInfo
	var release func()
	defer func() {
		if release != nil {
			release()
		}
	}()
	prepare := func() error {
		m.mu.Lock()
		full := m.active >= maxSessions
		m.mu.Unlock()
		if full && q.Source != "orca" {
			return ErrCapacity
		}
		if q.Source != "orca" && m.history == nil {
			return ErrUnavailable
		}
		var err error
		if q.Source != "orca" && q.WorkspaceID == "" && q.CWD == "" {
			q.CWD, err = m.opts.DefaultDir()
			if err != nil {
				return ErrUnavailable
			}
		}
		workspace, err = m.resolveWorkspace(ctx, &q)
		if err != nil {
			return err
		}
		if !filepath.IsAbs(q.CWD) || len(filepath.VolumeName(q.CWD)) != 2 {
			return crypto.ErrWire
		}
		q.CWD = filepath.Clean(q.CWD)
		release, err = files.PinWorkspace(q.CWD, m.opts.DataDir)
		if err != nil {
			return crypto.ErrWire
		}
		if workspace.Path == "" || !samePath(workspace.Path, q.CWD) {
			workspace = localWorkspace(q.CWD)
		}
		workspace.fillGit()
		return nil
	}
	return once(ctx, m, device, q.IdempotencyKey, "create_task", body, prepare, func() (AgentSession, error) {
		if q.Source == "orca" {
			return m.orca.launch(ctx, q, workspace)
		}
		if q.PermissionMode == "" {
			q.PermissionMode = "on-request"
		}
		now := time.Now().UTC()
		session := AgentSession{SessionID: crypto.Nonce(), Provider: q.Provider, Title: first(strings.TrimSpace(q.Title), q.Provider), CWD: q.CWD, Source: "pane_managed", CreatedAt: now, UpdatedAt: now,
			WorkspaceID: workspace.WorkspaceID, WorkspaceName: workspace.Name, RepoName: workspace.Repo, Branch: workspace.Branch, Model: q.Model, Effort: q.Effort, PermissionMode: q.PermissionMode}
		unpin := release
		release = nil // transfer ownership to the process, including launch failure
		return m.start(ctx, session, nil, q.Prompt, unpin)
	})
}

func (m *Manager) start(ctx context.Context, q AgentSession, prior *managed, prompt string, release func()) (result AgentSession, err error) {
	m.mu.Lock()
	if m.ctx.Err() != nil || m.active >= maxSessions {
		m.mu.Unlock()
		release()
		return result, ErrCapacity
	}
	m.active++
	m.workers.Add(1)
	m.mu.Unlock()
	// Transfer ownership to the reader only after a successful handshake.
	life, cancel := context.WithCancel(m.ctx)
	var r *rpc
	cleanup := func() {
		cancel()
		if r != nil {
			r.close()
		}
		release()
		m.mu.Lock()
		m.active--
		m.mu.Unlock()
		m.workers.Done()
	}
	defer func() {
		if err != nil {
			cleanup()
		}
	}()
	cwd := q.CWD
	if ctx.Err() != nil {
		return result, ErrUnavailable
	}
	timeout := time.AfterFunc(20*time.Second, cancel)
	defer timeout.Stop()
	stop := context.AfterFunc(ctx, cancel)
	defer stop()
	r, err = startRPC(life, m.opts.Command(q.Provider), cwd)
	if err != nil || !r.initialize(q.Provider) {
		return result, ErrUnavailable
	}
	var remote string
	requestID := 2
	if q.Provider == Codex {
		var saved string
		// Codex does not create a resumable rollout until the first turn.
		// Never substitute a new thread for one with an existing transcript.
		if prior != nil && len(prior.messages) > 0 {
			saved = prior.remote
		}
		remote = r.startThread(q, saved)
	} else {
		remote, requestID = r.newSession(q)
	}
	if remote == "" || len(remote) > 512 || !timeout.Stop() || !stop() || ctx.Err() != nil || life.Err() != nil {
		return result, ErrUnavailable
	}
	now := time.Now().UTC()
	q.Writable, q.Resumable, q.Status = true, false, "idle"
	s := &managed{AgentSession: q,
		ctx: life, cancel: cancel, instance: crypto.Nonce(), remote: remote, requestID: requestID, out: make(chan object, 32), deadline: now.Add(idleLimit)}
	if prior != nil {
		s.messages, s.bytes = slices.Clone(prior.messages), prior.bytes
	}
	if strings.TrimSpace(prompt) != "" {
		if err = s.send(prompt); err != nil {
			return result, err
		}
	}
	// Commit a replacement thread ID before the writer can send its first turn.
	if (prior == nil || prior.remote != remote) && m.history.save(s.snapshot()) != nil {
		return result, ErrUnavailable
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	if life.Err() != nil || ctx.Err() != nil {
		return result, ErrUnavailable
	}
	// Retain a small, bounded history of stopped sessions.
	if prior == nil && len(m.sessions) >= historyLimit {
		var oldest *managed
		for _, x := range m.sessions {
			if !x.Writable && !x.resuming && (oldest == nil || x.UpdatedAt.Before(oldest.UpdatedAt)) {
				oldest = x
			}
		}
		if oldest != nil {
			delete(m.sessions, oldest.SessionID)
		}
	}
	s.manager = m
	m.sessions[s.SessionID] = s
	s.changed()
	go func() { defer cleanup(); s.serve(r) }()
	return s.AgentSession, nil
}

func (m *Manager) lookup(id string) (*managed, error) {
	s := m.sessions[id]
	if s == nil {
		if _, ok := m.discovered[id]; ok {
			return nil, ErrReadOnlySession
		}
		return nil, ErrSessionUnknown
	}
	if !s.Writable || s.ctx.Err() != nil {
		return nil, ErrReadOnlySession
	}
	return s, nil
}

func (m *Manager) Send(ctx context.Context, device string, q SendRequest) (AgentSession, error) {
	if !crypto.ValidID(q.SessionID) || strings.TrimSpace(q.Message) == "" || len(q.Message) > 64<<10 {
		return AgentSession{}, crypto.ErrWire
	}
	args := object{"message": q.Message}
	if q.Now {
		args["now"] = true
	}
	body := idempotency.Body{Target: q.SessionID, Arguments: args}
	if strings.HasPrefix(q.SessionID, "orca_") {
		return m.orca.send(ctx, device, q, body)
	}
	prepare := func() error {
		m.discoverIfUnmanaged(q.SessionID)
		m.mu.Lock()
		defer m.mu.Unlock()
		if prior := m.sessions[q.SessionID]; prior != nil && prior.Resumable {
			if prior.resuming {
				return ErrConflict
			}
			return nil
		}
		s, err := m.lookup(q.SessionID)
		if err == nil && s.turn != "" {
			return ErrConflict
		}
		return err
	}
	return once(ctx, m, device, q.IdempotencyKey, "send_message", body, prepare, func() (AgentSession, error) {
		m.mu.Lock()
		if prior := m.sessions[q.SessionID]; prior != nil && prior.Resumable {
			if prior.resuming {
				m.mu.Unlock()
				return AgentSession{}, ErrConflict
			}
			prior.resuming = true
			m.mu.Unlock()
			defer func() { m.mu.Lock(); prior.resuming = false; m.mu.Unlock() }()
			release, err := files.PinWorkspace(prior.CWD, m.opts.DataDir)
			if err != nil {
				return AgentSession{}, ErrUnavailable
			}
			return m.start(ctx, prior.AgentSession, prior, q.Message, release)
		}
		defer m.mu.Unlock()
		s, err := m.lookup(q.SessionID)
		if err != nil {
			return AgentSession{}, err
		}
		if ctx.Err() != nil {
			return AgentSession{}, ErrUnavailable
		}
		if err = s.send(q.Message); err != nil {
			return AgentSession{}, err
		}
		return s.AgentSession, nil
	})
}

func (s *managed) send(text string) error {
	if s.turn != "" {
		return ErrConflict
	}
	s.requestID++
	var msg object
	if s.Provider == Codex {
		msg = s.startTurn(text)
	} else {
		msg = s.prompt(text)
	}
	if !s.queue(msg) {
		return ErrUnavailable
	}
	s.turn = crypto.Nonce()
	s.Status = "running"
	s.CanInterrupt = true
	s.message("user", text, "", false)
	s.deadline = s.UpdatedAt.Add(turnLimit)
	if s.Provider == Codex {
		s.deadline = s.UpdatedAt.Add(30 * time.Second)
	}
	return nil
}

func (m *Manager) Interrupt(ctx context.Context, id string) (AgentSession, error) {
	if !crypto.ValidID(id) {
		return AgentSession{}, crypto.ErrWire
	}
	if strings.HasPrefix(id, "orca_") {
		if _, err := m.orca.session(ctx, id); err != nil {
			return AgentSession{}, err
		}
		return AgentSession{}, ErrReadOnlySession
	}
	m.discoverIfUnmanaged(id)
	m.mu.Lock()
	defer m.mu.Unlock()
	s, err := m.lookup(id)
	if err != nil {
		return AgentSession{}, err
	}
	if ctx.Err() != nil {
		return AgentSession{}, ErrUnavailable
	}
	if s.turn != "" && s.Status != "interrupting" {
		s.Status = "interrupting"
		s.CanInterrupt = false
		s.changed()
		s.UpdatedAt = time.Now().UTC()
		s.deadline = s.UpdatedAt.Add(15 * time.Second)
		// A Codex turn may still be waiting for its ID. Bind cancellation to
		// that exact turn once the start response arrives.
		if s.Provider == Antigravity {
			s.cancelPrompt()
		} else if s.remoteTurn != "" {
			s.interruptTurn()
		}
		for key, a := range m.pending {
			if a.session == s {
				if s.Provider == Antigravity {
					a.deny = acpCancelled()
				}
				m.answer(key, false)
			}
		}
		if s.ctx.Err() != nil {
			return AgentSession{}, ErrUnavailable
		}
	}
	return s.AgentSession, nil
}

func (s *managed) finish(failed bool) *events.Event {
	if s.turn == "" {
		return nil
	}
	typ := TurnCompleted
	if failed {
		typ = TurnFailed
		s.message("system", "Agent turn failed.", "", false)
	}
	for key, a := range s.manager.pending {
		if a.session == s {
			delete(s.manager.pending, key)
		}
	}
	e := &events.Event{Agent: s.Provider, EventType: typ, DedupeKey: typ + "_" + s.turn, Delivery: events.DirectOnly}
	s.turn, s.remoteTurn = "", ""
	s.patches = nil
	s.Status = "idle"
	s.CanInterrupt = false
	s.changed()
	s.UpdatedAt = time.Now().UTC()
	s.deadline = s.UpdatedAt.Add(idleLimit)
	return e
}

func (m *Manager) disconnected(s *managed) {
	m.mu.Lock()
	event := s.finish(true)
	s.Status = "stopped"
	if event != nil {
		s.Status = "failed"
	}
	s.Writable = false
	s.Resumable = s.Provider == Codex && s.remote != "" && s.Status == "stopped"
	s.changed()
	s.UpdatedAt = time.Now().UTC()
	m.mu.Unlock()
	if m.ctx.Err() == nil {
		m.emit(event)
	}
}

func (m *Manager) Counts() (active, pending int) {
	m.mu.Lock()
	defer m.mu.Unlock()
	for _, s := range m.sessions {
		if s.Writable {
			active++
		}
	}
	return active, len(m.approvals(""))
}

func (m *Manager) Overview() ([]AgentSession, []Approval) {
	d := m.Dashboard(m.ctx)
	return d.Sessions, d.PendingApprovals
}

func (m *Manager) localSessions() ([]AgentSession, []Approval) {
	m.refresh()
	m.mu.Lock()
	defer m.mu.Unlock()
	list := make([]AgentSession, 0, len(m.sessions)+len(m.discovered))
	known := make(map[string]bool)
	for _, s := range m.sessions {
		list = append(list, s.AgentSession)
		if s.Provider == Codex && s.remote != "" {
			known["cli_"+crypto.SHA256([]byte(Codex+s.remote))] = true
		}
	}
	for _, s := range m.discovered {
		if !known[s.SessionID] {
			list = append(list, s)
		}
	}
	return list, m.approvals("")
}

func (m *Manager) Session(id string) (Detail, error) {
	return m.SessionContext(m.ctx, id)
}

func (m *Manager) SessionContext(ctx context.Context, id string) (Detail, error) {
	if !crypto.ValidID(id) {
		return Detail{}, crypto.ErrWire
	}
	if strings.HasPrefix(id, "orca_") {
		return m.orca.read(ctx, id)
	}
	m.discoverIfUnmanaged(id)
	m.mu.Lock()
	defer m.mu.Unlock()
	if s := m.sessions[id]; s != nil {
		return Detail{s.AgentSession, append([]Message{}, s.messages...), m.approvals(id)}, nil
	}
	if d, ok := m.discovered[id]; ok {
		return Detail{d, []Message{}, []Approval{}}, nil
	}
	return Detail{}, ErrSessionUnknown
}

func newestFirst(list []AgentSession) {
	slices.SortFunc(list, func(a, b AgentSession) int { return b.UpdatedAt.Compare(a.UpdatedAt) })
}
