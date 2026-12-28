// Package server assembles the three independent Windows listeners.
package server

import (
	"context"
	"errors"
	"net"
	"net/http"
	"path/filepath"
	"sync"
	"sync/atomic"
	"time"

	"golang.org/x/time/rate"
	"pane/daemon/internal/admin"
	"pane/daemon/internal/agent"
	"pane/daemon/internal/crypto"
	"pane/daemon/internal/discovery"
	"pane/daemon/internal/events"
	"pane/daemon/internal/files"
	"pane/daemon/internal/idempotency"
	"pane/daemon/internal/lifecycle"
	"pane/daemon/internal/media"
	"pane/daemon/internal/netguard"
	"pane/daemon/internal/pairing"
	"pane/daemon/internal/signaling"
	"pane/daemon/internal/store"
	"pane/daemon/internal/transport/mtls"
)

type Config struct {
	DataDir, MTLSAddr, PairAddr, AdminAddr, FFmpegDir string
	DisableMDNS                                       bool
	AgentRunner                                       agent.Runner
	OrcaRunner                                        agent.Runner
	OrcaBin                                           string
	AgentCommand                                      agent.Command
	AgentDiscover                                     func() []agent.AgentSession
	AgentApprovalTTL                                  time.Duration
}

type Server struct {
	dir          string
	db           *store.Store
	registry     *files.Registry
	ledger       *idempotency.Ledger
	channels     *signaling.Channels
	power        *lifecycle.PowerGuard
	engine       *media.Engine
	matrix       agent.Matrix
	agents       *agent.Manager
	agentSlots   chan struct{}
	agentStreams chan struct{}

	pairing                        *admin.Pairing
	pair                           *http.Server
	business                       *mtls.Server
	local                          *admin.Server
	mdns                           *discovery.Advertiser
	pairListener, businessListener net.Listener
	failures                       chan error
	serving                        sync.WaitGroup
	closed                         atomic.Bool
	handlers                       sync.RWMutex
	shutdown                       func() error

	policy           sync.RWMutex
	trash            sync.RWMutex // serialize tag changes with local review and organize
	mu               sync.Mutex
	clients          map[net.Conn]*client
	wanMu            sync.Mutex
	wan              store.WANSettings
	wanClients       map[net.Conn]*wanClient
	feeds            map[string]*events.Ledger
	last             atomic.Pointer[netguard.Connection]
	playback, bulk   chan struct{}
	thumb, filmstrip chan struct{}
}

func Start(c Config) (*Server, error) {
	if c.DataDir == "" {
		return nil, errors.New("private data directory required")
	}
	dir, err := filepath.Abs(c.DataDir)
	if err != nil {
		return nil, err
	}
	if c.FFmpegDir != "" {
		c.FFmpegDir, err = filepath.Abs(c.FFmpegDir)
		if err != nil {
			return nil, err
		}
	}
	if c.AdminAddr == "" {
		c.AdminAddr = "127.0.0.1:0"
	}
	if c.MTLSAddr == "" {
		c.MTLSAddr = ":44771"
	}
	if c.PairAddr == "" {
		c.PairAddr = ":44772"
	}
	s := &Server{dir: dir, registry: files.NewRegistry(), power: lifecycle.NewPowerGuard(), failures: make(chan error, 3),
		clients: make(map[net.Conn]*client), wanClients: make(map[net.Conn]*wanClient), feeds: make(map[string]*events.Ledger),
		playback: make(chan struct{}, 8), bulk: make(chan struct{}, 4),
		thumb: make(chan struct{}, 4), filmstrip: make(chan struct{}, 2)}
	s.shutdown = sync.OnceValue(s.close)
	ok := false
	defer func() {
		if !ok {
			_ = s.Close()
		}
	}()

	// Exclusive ledger opener also prevents concurrent hosts from replacing
	// the bootstrap record or running crash recovery against a live daemon.
	s.ledger, err = idempotency.Open(filepath.Join(dir, "operations.db"))
	if err != nil {
		return nil, err
	}
	if err = s.registry.Protect(dir); err != nil {
		return nil, err
	}
	s.db, err = store.OpenHost(filepath.Join(dir, "host.db"))
	if err != nil {
		return nil, err
	}
	s.wan, err = s.db.WANSettings()
	if err != nil {
		return nil, err
	}
	s.channels, err = signaling.NewChannels(s.db, 60)
	if err != nil {
		return nil, err
	}
	shares, err := s.db.Shares()
	if err != nil {
		return nil, err
	}
	for _, share := range shares {
		err = s.registry.AddGranted(share.ID, share.Path, share.Permissions, share.Grant, func(root files.FileVersion) error {
			if root.VolumeSerial != share.Root.VolumeSerial || root.FileID != share.Root.FileID {
				return files.VersionMismatch
			}
			return nil
		})
		if err != nil {
			return nil, err
		}
	}
	s.engine = media.New(s.registry, media.Config{TempRoot: dir, FFmpegDir: c.FFmpegDir, BeginPlayback: func() (func(), error) {
		lease, err := s.power.Acquire(lifecycle.Transcode)
		if err != nil {
			return nil, err
		}
		return func() { _ = lease.Release() }, nil
	}})
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	s.matrix = agent.Probe(ctx, c.AgentRunner)
	cancel()
	s.agentSlots = make(chan struct{}, 8)
	s.agentStreams = make(chan struct{}, 16)
	s.agents = agent.NewManager(agent.Options{
		OrcaRunner: c.OrcaRunner, OrcaBin: c.OrcaBin, Shares: s.agentShares,
		DataDir: dir, Ledger: s.ledger, DefaultDir: s.agentWorkspace, Command: c.AgentCommand,
		Discover: c.AgentDiscover, ApprovalTTL: c.AgentApprovalTTL, OnEvent: s.agentEvent,
	})
	s.pairing = admin.NewPairing(pairing.NewHost(s.db))
	s.pair, err = s.pairing.Host.LANServerWithResult(s.pairing.Approve, s.pairing.Finished)
	if err != nil {
		return nil, err
	}
	s.business, err = mtls.NewServer(s.db, s.admit(http.HandlerFunc(s.serveBusiness)))
	if err != nil {
		return nil, err
	}
	s.pairListener, err = listen(c.PairAddr)
	if err != nil {
		return nil, err
	}
	s.businessListener, err = listen(c.MTLSAddr)
	if err != nil {
		return nil, err
	}
	original := s.pair.Handler
	s.pair.ConnContext = func(ctx context.Context, c net.Conn) context.Context { return context.WithValue(ctx, socketKey{}, c) }
	limiter := rate.NewLimiter(4, 32)
	s.pair.Handler = s.admit(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if !limiter.Allow() {
			w.WriteHeader(http.StatusTooManyRequests)
			return
		}
		if r.URL.Path != "/pair/challenge" && r.URL.Path != "/pair/response" {
			w.WriteHeader(http.StatusForbidden)
			return
		}
		if !s.directLAN(w, r, s.pairListener, original) {
			w.WriteHeader(http.StatusForbidden)
		}
	}))
	a, b := s.pairListener.Addr().(*net.TCPAddr).AddrPort(), s.businessListener.Addr().(*net.TCPAddr).AddrPort()
	if !c.DisableMDNS {
		s.mdns, _ = discovery.Start(discovery.ServiceInfo{HostID: s.db.LocalID(), Fingerprint: s.db.Identity().Fingerprint(), PairPort: a.Port(), MTLSPort: b.Port()}, a.Addr(), b.Addr())
	}
	s.local, err = admin.Listen(dir, c.AdminAddr, s.admit(http.HandlerFunc(s.serveAdmin)))
	if err != nil {
		return nil, err
	}
	s.serve(func() error { return s.pair.ServeTLS(s.pairListener, "", "") })
	s.serve(func() error { return s.business.Serve(s.businessListener) })
	s.serve(s.local.Serve)
	ok = true
	return s, nil
}

// Numeric bind addresses only. Even binding never needs a DNS lookup.
func listen(addr string) (net.Listener, error) {
	host, port, err := net.SplitHostPort(addr)
	if err != nil || host != "" && net.ParseIP(host) == nil {
		return nil, crypto.ErrWire
	}
	for _, d := range port {
		if d < '0' || d > '9' {
			return nil, crypto.ErrWire
		}
	}
	return net.Listen("tcp", addr)
}

func (s *Server) serve(fn func() error) {
	s.serving.Go(func() {
		if err := fn(); err != nil && !s.closed.Load() {
			s.failures <- err
		}
	})
}

func (s *Server) admit(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		s.handlers.RLock()
		defer s.handlers.RUnlock()
		if s.closed.Load() {
			panic(http.ErrAbortHandler)
		}
		w.Header().Set("Cache-Control", "no-store")
		next.ServeHTTP(w, r)
	})
}

func (s *Server) Errors() <-chan error { return s.failures }
func (s *Server) Close() error         { return s.shutdown() }

// ProbeEncoders lets the local desktop reuse the playback engine's cached
// hardware check without adding a network operation.
func (s *Server) ProbeEncoders(ctx context.Context) (media.Encoders, error) {
	return s.engine.ProbeEncoders(ctx)
}

// ActiveConnections counts authenticated business sessions for the local UI.
func (s *Server) ActiveConnections() int {
	s.mu.Lock()
	defer s.mu.Unlock()
	return len(s.clients)
}

func (s *Server) close() error {
	s.closed.Store(true)
	// Cancel even a pending CLI handshake. Drain event producers before
	// taking handlers exclusively or closing per-device feeds.
	if s.agents != nil {
		s.agents.Close()
	}
	var result error
	add := func(err error) { result = errors.Join(result, err) }
	if s.pairing != nil {
		s.pairing.Close()
	}
	if s.local != nil {
		add(s.local.Close())
	}
	if s.pair != nil {
		add(s.pair.Close())
	}
	if s.business != nil {
		add(s.business.Close())
	}
	if s.businessListener != nil {
		_ = s.businessListener.Close()
	}
	if s.pairListener != nil {
		_ = s.pairListener.Close()
	}
	if s.mdns != nil {
		add(s.mdns.Close())
	}
	s.serving.Wait()
	// http.Server.Close does not wait for running HTTP/2 handlers.
	s.handlers.Lock()
	defer s.handlers.Unlock()
	s.closeClients("")
	for _, feed := range s.feeds {
		add(feed.Close())
	}
	add(s.registry.Close())
	add(s.power.Close())
	if s.db != nil {
		add(s.db.Close())
	}
	if s.ledger != nil {
		add(s.ledger.Close())
	}
	return result
}

func (s *Server) feed(device string) (*events.Ledger, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if f := s.feeds[device]; f != nil {
		return f, nil
	}
	name := "events-" + crypto.SHA256([]byte(device)) + ".db"
	f, err := events.Open(filepath.Join(s.dir, name), device, events.Retention{MaxAge: 7 * 24 * time.Hour, MaxCount: 1024})
	if err == nil {
		s.feeds[device] = f
	}
	return f, err
}

// Publish is exclusively for trusted local producers. There is no inbound
// network operation to append events or route them to a different device.
func (s *Server) Publish(ctx context.Context, device string, e events.Event) error {
	s.handlers.RLock()
	defer s.handlers.RUnlock()
	if s.closed.Load() {
		return events.ErrOffline
	}
	if _, err := s.db.Peer(device); err != nil {
		return err
	}
	f, err := s.feed(device)
	if err != nil {
		return err
	}
	_, _, err = f.Publish(ctx, e)
	return err
}
