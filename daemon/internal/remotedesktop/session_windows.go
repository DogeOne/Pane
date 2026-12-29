package remotedesktop

import (
	"context"
	"errors"
	"slices"
	"sync"
	"time"

	"pane/daemon/internal/crypto"
	"pane/daemon/internal/lifecycle"
	"pane/daemon/internal/store"
)

var (
	ErrMonitorChanged = errors.New("monitor_changed")
	ErrDisabled       = errors.New("remote_control_disabled")
	ErrUnavailable    = errors.New("desktop_unavailable")
	ErrFFmpeg         = errors.New("ffmpeg_unavailable")
	ErrInput          = errors.New("remote_input_disabled")
	ErrClipboard      = errors.New("remote_clipboard_disabled")
	ErrSession        = errors.New("session_not_found")
	ErrAttached       = errors.New("stream_attached")
)

type Request struct {
	MonitorIndex int    `json:"monitorIndex"`
	MaxWidth     int    `json:"maxWidth"`
	FPS          int    `json:"fps"`
	BitrateKbps  int    `json:"bitrateKbps"`
	DisplayID    string `json:"displayId,omitempty"`
	HoldLeaseMs  int    `json:"holdLeaseMs,omitempty,omitzero"`
	EnableAudio  bool   `json:"enableAudio,omitempty,omitzero"`
}

type SessionInfo struct {
	SessionID      string `json:"sessionId"`
	MonitorIndex   int    `json:"monitorIndex"`
	SourceWidth    int    `json:"sourceWidth"`
	SourceHeight   int    `json:"sourceHeight"`
	StreamWidth    int    `json:"streamWidth"`
	StreamHeight   int    `json:"streamHeight"`
	FPS            int    `json:"fps"`
	Encoder        string `json:"encoder"`
	AllowInput     bool   `json:"allowInput"`
	AllowClipboard bool   `json:"allowClipboard"`
	AllowAudio     bool   `json:"allowAudio,omitempty,omitzero"`
	HoldLeaseMs    int    `json:"holdLeaseMs,omitempty,omitzero"`
}

func (r Request) spec(monitors []Monitor) (CaptureSpec, error) {
	if r.HoldLeaseMs != 0 && (r.HoldLeaseMs < 1500 || r.HoldLeaseMs > 15000) {
		return CaptureSpec{}, crypto.ErrWire
	}
	if r.MonitorIndex >= 0 && slices.Contains([]int{960, 1280, 1600, 1920}, r.MaxWidth) &&
		slices.Contains([]int{15, 30, 60}, r.FPS) && r.BitrateKbps >= 500 && r.BitrateKbps <= 20000 {
		if r.DisplayID != "" && !slices.ContainsFunc(monitors, func(m Monitor) bool {
			return m.Index == r.MonitorIndex && r.DisplayID == m.DisplayID
		}) {
			return CaptureSpec{}, ErrMonitorChanged
		}
		for _, m := range monitors {
			if m.Index == r.MonitorIndex && m.Width >= 64 && m.Height >= 64 {
				maxW, maxH := r.MaxWidth, r.MaxWidth*9/16
				if m.Height > m.Width {
					maxW, maxH = maxH, maxW
				}
				scale := min(1.0, float64(maxW)/float64(m.Width), float64(maxH)/float64(m.Height))
				even := func(n int) int { return max(64, min(n, int(float64(n)*scale+1))&^1) }
				w, h := even(m.Width), even(m.Height)
				return CaptureSpec{m, w, h, r.FPS, r.BitrateKbps}, nil
			}
		}
	}
	return CaptureSpec{}, crypto.ErrWire
}

type Desktop struct {
	Monitors  func() []Monitor
	Operable  func() bool
	Screen    ScreenCapturer
	Audio     AudioCapturer
	Input     InputInjector
	Clipboard ClipboardStore
}

type session struct {
	info            SessionInfo
	device          string
	monitor, bounds Monitor
	lease           *lifecycle.Lease
	ctx             context.Context
	cancel          context.CancelFunc
	done            chan struct{}
	frames          *frameQueue
	held            pressed
	holdLease       time.Duration
	holdTimer       *time.Timer
	holdUntil       time.Time
	attached        bool
	audioRequested  bool
	audio           *audioAttachment
	idle            *time.Timer
}

// Manager serializes admission, settings changes and side effects. Capture
// and network writes run outside the lock and observe the session context.
type Manager struct {
	mu                  sync.Mutex
	clipboardIO         sync.Mutex
	clipboardGeneration uint64 // protected by mu, invalidates even a revoke followed by a new grant
	desktop             Desktop
	db                  *store.RemoteControlStore
	power               *lifecycle.PowerGuard
	settings            store.RemoteControlSettings
	active              *session
	closed              bool
}

func NewManager(db *store.RemoteControlStore, power *lifecycle.PowerGuard, desktop Desktop) (*Manager, error) {
	v, err := db.RemoteControlSettings()
	if err != nil {
		return nil, err
	}
	return &Manager{db: db, power: power, desktop: desktop, settings: v}, nil
}

func (m *Manager) Status() (store.RemoteControlSettings, bool) {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.settings, m.active != nil
}

func (m *Manager) Describe(info RemoteInfo) RemoteInfo {
	v, active := m.Status()
	info.HoldLeaseSupported = true
	info.NativeSupported = m.desktop.Screen.Available()
	info.AllowAudio = v.AllowAudio
	info.AudioSupported = m.desktop.Audio != nil && m.desktop.Audio.Available()
	info.DesktopOperable = m.desktop.Operable()
	info.NativeEnabled, info.AllowInput, info.AllowClipboard, info.ActiveSession = v.Enabled, v.AllowInput, v.AllowClipboard, active
	info.Monitors = displaySnapshot(m.desktop.Monitors())
	return info
}

func (m *Manager) Update(change func(*store.RemoteControlSettings)) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.closed {
		return ErrUnavailable
	}
	v := m.settings
	change(&v)
	if v.AllowClipboard != m.settings.AllowClipboard {
		m.clipboardGeneration++
	}
	if !v.AllowAudio && m.active != nil {
		m.active.audioRequested = false
		m.active.stopAudio()
	}
	if !v.Enabled {
		m.stopLocked()
	} else if !v.AllowInput && m.active != nil {
		m.active.held.release(m.desktop.Input)
		if !m.active.held.active() {
			m.active.stopHoldTimer()
		}
	}
	if err := m.db.SetRemoteControlSettings(v); err != nil {
		// Never expand access on a persistence failure. Honor restrictions
		// immediately even if the local operator needs to retry the save.
		m.settings.Enabled = m.settings.Enabled && v.Enabled
		m.settings.AllowInput = m.settings.AllowInput && v.AllowInput
		m.settings.AllowClipboard = m.settings.AllowClipboard && v.AllowClipboard
		m.settings.AllowAudio = m.settings.AllowAudio && v.AllowAudio
		return err
	}
	m.settings = v
	return nil
}

func (m *Manager) stopLocked() {
	s := m.active
	if s == nil {
		return
	}
	m.active = nil
	s.stopHoldTimer()
	if s.idle != nil {
		s.idle.Stop()
	}
	s.cancel()
	s.stopAudio()
	s.held.release(m.desktop.Input)
	<-s.done // the Job and all FFmpeg pipes are closed before admitting a successor
	_ = s.lease.Release()
}

func (m *Manager) Close() {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.closed = true
	m.stopLocked()
}

// StopLocal covers the emergency stop (empty device) and device revocation.
func (m *Manager) StopLocal(device string) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.active != nil && (device == "" || m.active.device == device) {
		m.stopLocked()
	}
}

func (m *Manager) Stop(device, id string) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.active == nil || m.active.info.SessionID != id {
		return nil
	}
	if m.active.device != device {
		return ErrSession
	}
	m.stopLocked()
	return nil
}

func (m *Manager) begin(link context.Context, device string, r Request) (*session, CaptureSpec, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if !m.settings.Enabled {
		return nil, CaptureSpec{}, ErrDisabled
	}
	if m.closed || link.Err() != nil || !m.desktop.Operable() {
		return nil, CaptureSpec{}, ErrUnavailable
	}
	monitors := displaySnapshot(m.desktop.Monitors())
	spec, err := r.spec(monitors)
	if err != nil {
		return nil, CaptureSpec{}, err
	}
	if !m.desktop.Screen.Available() {
		return nil, CaptureSpec{}, ErrFFmpeg
	}
	m.stopLocked()
	lease, err := m.power.Acquire(lifecycle.RemoteDesktop)
	if err != nil {
		return nil, CaptureSpec{}, ErrUnavailable
	}
	ctx, cancel := context.WithCancel(link)
	mon := spec.Monitor
	s := &session{device: device, monitor: mon, bounds: virtualBounds(monitors), lease: lease,
		ctx: ctx, cancel: cancel, done: make(chan struct{}), frames: newFrameQueue(),
		holdLease:      time.Duration(r.HoldLeaseMs) * time.Millisecond,
		audioRequested: m.settings.AllowAudio && r.EnableAudio,
		info: SessionInfo{SessionID: crypto.Nonce(), MonitorIndex: mon.Index, SourceWidth: mon.Width, SourceHeight: mon.Height,
			HoldLeaseMs: r.HoldLeaseMs,
			StreamWidth: spec.Width, StreamHeight: spec.Height, FPS: r.FPS, AllowInput: m.settings.AllowInput, AllowClipboard: m.settings.AllowClipboard}}
	m.active = s
	return s, spec, nil
}

// Wait for the first decodable keyframe so the response names the actual
// encoder, even when either capture or the preferred GPU failed at startup.
func (m *Manager) Start(ctx, link context.Context, device string, r Request) (SessionInfo, error) {
	s, spec, err := m.begin(link, device, r)
	if err != nil {
		return SessionInfo{}, err
	}
	ready := make(chan string, 1)
	go func() {
		first := true
		_ = m.desktop.Screen.Capture(s.ctx, spec, func(encoder string, f Frame) error {
			if s.ctx.Err() != nil {
				return s.ctx.Err()
			}
			if !s.frames.enqueue(f) {
				return nil
			}
			if first {
				ready <- encoder
				first = false
			}
			return nil
		})
		s.cancel()
		close(s.done)
		_ = m.Stop(device, s.info.SessionID)
	}()
	go m.watch(s)
	timeout := time.NewTimer(startupBudget)
	defer timeout.Stop()
	select {
	case encoder := <-ready:
		// A device probe must not hold the manager lock during a local stop.
		settings, _ := m.Status()
		supported := r.EnableAudio && settings.AllowAudio && m.desktop.Audio != nil && m.desktop.Audio.Available()
		m.mu.Lock()
		if ctx.Err() == nil && s.ctx.Err() == nil && s == m.active {
			defer m.mu.Unlock()
			s.info.Encoder = encoder
			s.info.AllowAudio = s.audioRequested && supported && m.settings.AllowAudio
			s.idle = time.AfterFunc(15*time.Second, func() {
				m.mu.Lock()
				defer m.mu.Unlock()
				if m.active == s && !s.attached {
					m.stopLocked()
				}
			})
			return s.info, nil
		}
		m.mu.Unlock()
	case <-s.done:
	case <-timeout.C:
	case <-ctx.Done():
	}
	_ = m.Stop(device, s.info.SessionID)
	return SessionInfo{}, ErrFFmpeg
}

func (m *Manager) watch(s *session) {
	ticker := time.NewTicker(time.Second)
	defer ticker.Stop()
	for {
		select {
		case <-s.ctx.Done():
			return
		case <-ticker.C:
			// Hot-plugging or rearranging monitors invalidates the virtual
			// coordinates and may bind a capture index to a different display.
			monitors := displaySnapshot(m.desktop.Monitors())
			if !m.desktop.Operable() || !slices.Contains(monitors, s.monitor) || virtualBounds(monitors) != s.bounds {
				_ = m.Stop(s.device, s.info.SessionID)
				return
			}
		}
	}
}

func (m *Manager) owned(device, id string) bool {
	s := m.active
	return s != nil && s.device == device && s.info.SessionID == id && s.ctx.Err() == nil && s.info.Encoder != ""
}

type Stream struct {
	Info    SessionInfo
	Ready   <-chan struct{}
	Next    func() (Frame, bool)
	Context context.Context
}

func (m *Manager) Attach(device, id string) (Stream, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if !m.owned(device, id) {
		return Stream{}, ErrSession
	}
	s := m.active
	if s.attached {
		return Stream{}, ErrAttached
	}
	s.attached = true
	s.idle.Stop()
	return Stream{s.info, s.frames.ready, s.frames.next, s.ctx}, nil
}

func (s *session) stopHoldTimer() {
	if s.holdTimer != nil {
		s.holdTimer.Stop()
		s.holdTimer = nil
	}
}

func (m *Manager) renewHoldLocked(s *session) {
	if s.holdLease == 0 {
		return
	}
	if !s.held.active() {
		s.stopHoldTimer()
		return
	}
	s.holdUntil = time.Now().Add(s.holdLease)
	if s.holdTimer != nil {
		s.holdTimer.Reset(s.holdLease)
		return
	}
	s.holdTimer = time.AfterFunc(s.holdLease, func() {
		m.mu.Lock()
		defer m.mu.Unlock()
		// A prior callback may already have been waiting on mu at renewal.
		if m.active == s && s.held.active() && !time.Now().Before(s.holdUntil) {
			m.stopLocked()
		}
	})
}

func (m *Manager) Input(ctx context.Context, device, id string, events []Event, keepalive bool) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	if !m.owned(device, id) {
		return ErrSession
	}
	s := m.active
	if !m.settings.AllowInput || !s.info.AllowInput {
		return ErrInput
	}
	var ops []Input
	if len(events) != 0 || !keepalive {
		var ok bool
		ops, ok = s.held.plan(events, s.monitor, s.bounds)
		if !ok {
			return crypto.ErrWire
		}
	}
	if !m.desktop.Operable() {
		m.stopLocked()
		return ErrUnavailable
	}
	if s.holdTimer != nil && !time.Now().Before(s.holdUntil) {
		m.stopLocked()
		return ErrSession
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	if len(ops) != 0 {
		n := m.desktop.Input.Send(ops)
		for _, e := range ops[:n] {
			s.held.track(e)
		}
		if n != len(ops) {
			m.stopLocked()
			return ErrUnavailable
		}
	}
	m.renewHoldLocked(s)
	return nil
}

// A nil text reads the clipboard. An explicit empty string clears its text.
func (m *Manager) Clipboard(ctx context.Context, device, id string, text *string) (string, error) {
	m.mu.Lock()
	if !m.owned(device, id) {
		m.mu.Unlock()
		return "", ErrSession
	}
	s, generation := m.active, m.clipboardGeneration
	allowed := m.settings.Enabled && m.settings.AllowClipboard && s.info.AllowClipboard
	m.mu.Unlock()
	if !allowed {
		return "", ErrClipboard
	}
	if text != nil && !validClipboard(*text) {
		return "", crypto.ErrWire
	}

	// A delayed-render owner can block GetClipboardData indefinitely. Neither
	// session teardown nor another request should queue behind that owner.
	if !m.clipboardIO.TryLock() {
		return "", errClipboard
	}
	check := func() error {
		m.mu.Lock()
		defer m.mu.Unlock()
		if ctx.Err() != nil || m.active != s || !m.owned(device, id) {
			return ErrSession
		}
		if generation != m.clipboardGeneration || !m.settings.Enabled || !m.settings.AllowClipboard {
			return ErrClipboard
		}
		if !m.desktop.Operable() {
			m.stopLocked()
			return ErrUnavailable
		}
		return nil
	}
	// Device revocation drains outstanding HTTP handlers. Detach a stalled
	// Windows call on cancellation, but keep the single slot until it exits.
	type result struct {
		value string
		err   error
	}
	done := make(chan result, 1)
	go func() {
		var r result
		if r.err = check(); r.err == nil {
			if text != nil {
				r.err = m.desktop.Clipboard.Write(*text, check)
			} else {
				r.value, r.err = m.desktop.Clipboard.Read()
				if r.err == nil && !validClipboard(r.value) {
					r.err = errClipboard
				}
			}
		}
		m.clipboardIO.Unlock()
		done <- r
	}()
	select {
	case <-ctx.Done():
		return "", ErrSession
	case <-s.ctx.Done():
		return "", ErrSession
	case r := <-done:
		if stale := check(); stale != nil {
			return "", stale
		}
		if r.err != nil {
			return "", r.err
		}
		return r.value, nil
	}
}
