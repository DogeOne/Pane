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
	SessionID string    `json:"sessionId"`
	Provider  string    `json:"provider"`
	Title     string    `json:"title"`
	CWD       string    `json:"cwd"`
	Status    string    `json:"status"`
	CreatedAt time.Time `json:"createdAt"`
	UpdatedAt time.Time `json:"updatedAt"`
	Writable  bool      `json:"writable"`
	Source    string    `json:"source"`
}

type Message struct {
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
	Provider       string `json:"provider"`
	Title          string `json:"title"`
	CWD            string `json:"cwd"`
	Prompt         string `json:"prompt"`
	IdempotencyKey string `json:"idempotencyKey"`
}

type SendRequest struct {
	SessionID      string `json:"sessionId"`
	Message        string `json:"message"`
	IdempotencyKey string `json:"idempotencyKey"`
}

type Options struct {
	DataDir     string
	DefaultDir  func() (string, error)
	Command     Command
	Discover    func() []AgentSession
	OnEvent     func(events.Event)
	ApprovalTTL time.Duration
}

type Manager struct {
	opts    Options
	ctx     context.Context
	cancel  context.CancelFunc
	workers sync.WaitGroup

	// Serializes admission with Close and all state transitions, including
	// approval claims. Never held across child I/O or callbacks.
	mu          sync.Mutex
	active      int
	sessions    map[string]*managed
	pending     map[string]*pending
	retries     map[retryKey]*receipt
	discovered  map[string]AgentSession
	discoveryMu sync.Mutex
	refreshAt   time.Time
}

type managed struct {
	AgentSession
	manager          *Manager
	ctx              context.Context
	cancel           context.CancelFunc
	out              chan object
	instance, remote string
	turn, remoteTurn string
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
	m := &Manager{opts: o, ctx: ctx, cancel: cancel, sessions: make(map[string]*managed), pending: make(map[string]*pending), retries: make(map[retryKey]*receipt)}
	m.workers.Go(m.sweep)
	return m
}

func (m *Manager) Close() {
	m.mu.Lock()
	m.cancel()
	m.mu.Unlock()
	m.workers.Wait()
}

func (m *Manager) sweep() {
	tick := time.NewTicker(time.Second)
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
			for key, r := range m.retries {
				if !r.expires.IsZero() && !now.Before(r.expires) {
					delete(m.retries, key)
				}
			}
			m.mu.Unlock()
		}
	}
}

func (m *Manager) emit(e *events.Event) {
	if e != nil && m.opts.OnEvent != nil {
		m.opts.OnEvent(*e)
	}
}

// Keys bind the entire operation, including its arguments, across all devices'
// concurrent HTTP/2 streams. Store no prompt bodies. Never evict a live claim.
type retryKey struct{ device, key string }
type receipt struct {
	digest  string
	done    chan struct{}
	value   any
	err     error
	expires time.Time
}

func once[T any](ctx context.Context, m *Manager, device, key string, body any, fn func() (T, error)) (T, error) {
	var zero T
	if !crypto.ValidID(device) || !crypto.ValidID(key) {
		return zero, crypto.ErrWire
	}
	digest, err := crypto.Digest(body)
	if err != nil {
		return zero, crypto.ErrWire
	}
	k := retryKey{device, key}
	m.mu.Lock()
	if m.ctx.Err() != nil || ctx.Err() != nil {
		m.mu.Unlock()
		return zero, ErrUnavailable
	}
	if r := m.retries[k]; r != nil {
		m.mu.Unlock()
		if r.digest != digest {
			return zero, ErrConflict
		}
		select {
		case <-ctx.Done():
			return zero, ErrUnavailable
		case <-r.done:
			if r.err != nil {
				return zero, r.err
			}
			v, ok := r.value.(T)
			if !ok {
				return zero, ErrConflict
			}
			return v, nil
		}
	}
	if len(m.retries) >= 4096 {
		m.mu.Unlock()
		return zero, ErrCapacity
	}
	r := &receipt{digest: digest, done: make(chan struct{})}
	m.retries[k] = r
	m.mu.Unlock()
	v, err := fn()
	m.mu.Lock()
	if err != nil {
		delete(m.retries, k)
	}
	r.value, r.err, r.expires = v, err, time.Now().Add(24*time.Hour)
	close(r.done)
	m.mu.Unlock()
	return v, err
}

func (m *Manager) Create(ctx context.Context, device string, q CreateRequest) (AgentSession, error) {
	if (q.Provider != Codex && q.Provider != Antigravity) || len(q.Title) > 512 || len(q.Prompt) > 64<<10 || len(q.CWD) > 32767 {
		return AgentSession{}, crypto.ErrWire
	}
	return once(ctx, m, device, q.IdempotencyKey, q, func() (AgentSession, error) {
		return m.create(ctx, q)
	})
}

func (m *Manager) create(ctx context.Context, q CreateRequest) (result AgentSession, err error) {
	m.mu.Lock()
	if m.ctx.Err() != nil || m.active >= maxSessions {
		m.mu.Unlock()
		return result, ErrCapacity
	}
	m.active++
	m.workers.Add(1)
	m.mu.Unlock()
	// Transfer ownership to the reader only after a successful handshake.
	life, cancel := context.WithCancel(m.ctx)
	var release func()
	var r *rpc
	cleanup := func() {
		cancel()
		if r != nil {
			r.close()
		}
		if release != nil {
			release()
		}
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
	if cwd == "" {
		cwd, err = m.opts.DefaultDir()
		if err != nil {
			return result, ErrUnavailable
		}
	}
	if !filepath.IsAbs(cwd) || len(filepath.VolumeName(cwd)) != 2 {
		return result, crypto.ErrWire
	}
	cwd = filepath.Clean(cwd)
	release, err = files.PinWorkspace(cwd, m.opts.DataDir)
	if err != nil {
		return result, crypto.ErrWire
	}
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
	if q.Provider == Codex {
		remote = r.startThread(cwd)
	} else {
		remote = r.newSession(cwd)
	}
	if remote == "" || len(remote) > 512 || !timeout.Stop() || !stop() || ctx.Err() != nil || life.Err() != nil {
		return result, ErrUnavailable
	}
	title := strings.TrimSpace(q.Title)
	if title == "" {
		title = q.Provider
	}
	now := time.Now().UTC()
	s := &managed{AgentSession: AgentSession{SessionID: crypto.Nonce(), Provider: q.Provider, Title: title, CWD: cwd, Source: "pane_managed", Status: "idle", Writable: true, CreatedAt: now, UpdatedAt: now},
		manager: m, ctx: life, cancel: cancel, instance: crypto.Nonce(), remote: remote, requestID: 2, out: make(chan object, 32), deadline: now.Add(idleLimit)}
	m.mu.Lock()
	defer m.mu.Unlock()
	if life.Err() != nil || ctx.Err() != nil {
		return result, ErrUnavailable
	}
	if strings.TrimSpace(q.Prompt) != "" {
		if err = s.send(q.Prompt); err != nil {
			return result, err
		}
	}
	// Retain a small, bounded history of stopped sessions.
	if len(m.sessions) >= 32 {
		var oldest *managed
		for _, x := range m.sessions {
			if !x.Writable && (oldest == nil || x.UpdatedAt.Before(oldest.UpdatedAt)) {
				oldest = x
			}
		}
		if oldest != nil {
			delete(m.sessions, oldest.SessionID)
		}
	}
	m.sessions[s.SessionID] = s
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
	return once(ctx, m, device, q.IdempotencyKey, q, func() (AgentSession, error) {
		m.mu.Lock()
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
	s.Status = "idle"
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
	m.refresh()
	m.mu.Lock()
	defer m.mu.Unlock()
	list := make([]AgentSession, 0, len(m.sessions)+len(m.discovered))
	for _, s := range m.sessions {
		list = append(list, s.AgentSession)
	}
	for _, s := range m.discovered {
		list = append(list, s)
	}
	newestFirst(list)
	return list, m.approvals("")
}

func (m *Manager) Session(id string) (Detail, error) {
	if !crypto.ValidID(id) {
		return Detail{}, crypto.ErrWire
	}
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
