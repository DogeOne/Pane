package server

import (
	"context"
	"encoding/json/v2"
	"errors"
	"math/rand/v2"
	"net"
	"net/netip"
	"sync"
	"sync/atomic"
	"time"

	"golang.org/x/sys/windows"
	"pane/daemon/internal/discovery"
	"pane/daemon/internal/netguard"
	"pane/daemon/internal/p2p"
	"pane/daemon/internal/signaling"
	"pane/daemon/internal/store"
	"pane/daemon/internal/stun"
)

type rendezvousWorker struct {
	server     *Server
	settings   store.WANSettings
	bind       netip.AddrPort
	ctx        context.Context
	stop       context.CancelFunc
	published  atomic.Bool
	pollFailed atomic.Bool
	current    atomic.Pointer[signaling.Rendezvous]
	changed    chan struct{}
	probeNow   chan chan struct{}
}

func (s *Server) restartSignalsLocked() {
	if s.signals != nil {
		s.signals.stop()
		s.signals = nil
	}
	s.observations = wanObservations{}
	if s.closed.Load() || !s.wan.Enabled || (s.wan.SignalURL == "" && len(s.wan.STUNServers) == 0) {
		return
	}
	ctx, stop := context.WithCancel(context.Background())
	w := &rendezvousWorker{
		server: s, settings: s.wan, bind: s.businessListener.Addr().(*net.TCPAddr).AddrPort(),
		ctx: ctx, stop: stop, changed: make(chan struct{}, 1), probeNow: make(chan chan struct{}),
	}
	s.signals = w
	s.signalWorkers.Go(func() { w.run(ctx) })
}

func (w *rendezvousWorker) recordHealth(health string) {
	s := w.server
	s.wanMu.Lock()
	defer s.wanMu.Unlock()
	if s.signals == w {
		s.observations.signalHealth = health
	}
}

func (w *rendezvousWorker) recordProbe(result stun.Result) {
	s := w.server
	s.wanMu.Lock()
	defer s.wanMu.Unlock()
	if s.signals != w {
		return
	}
	s.observations.natType = result.NATType
	s.observations.publicIPv4 = ""
	if ip := result.Mapped.Addr(); netguard.PublicIPv4(ip) {
		s.observations.publicIPv4 = ip.String()
	}
	s.observations.lastProbeUTC = time.Now().UTC().Format(time.RFC3339Nano)
}

func (w *rendezvousWorker) snapshot() signaling.Rendezvous {
	if c := w.current.Load(); c != nil {
		return *c
	}
	return signaling.Rendezvous{NATType: stun.Unknown}
}

// Resume runs on the desktop window thread. Neither notification waits
// for settings persistence, adapter enumeration or network I/O.
func (s *Server) Resume() {
	s.mdns.Resume()
	trigger(s.resume)
}

func (w *rendezvousWorker) refreshLocal() {
	endpoints, _ := netguard.DetectRemoteEndpointsForListener(w.bind, w.settings.AllowOverlay, w.settings.CustomEndpoint)
	c := signaling.Rendezvous{Kind: signaling.Announce, HostID: w.server.db.LocalID(), NATType: stun.Unknown}
	for _, ep := range endpoints {
		if ep.Mode == netguard.IPv6 && ep.Label == "IPv6" {
			c.NATType = stun.IPv6Direct
		}
		c.Endpoints = append(c.Endpoints, signaling.Endpoint{Address: ep.Address, Mode: ep.Mode})
	}
	w.current.Store(&c)
}

// STUN observes a UDP mapping. Only the public address can be reused,
// with our TCP listener port. Never infer overlay consent from a probe.
func (w *rendezvousWorker) acceptProbe(result stun.Result) bool {
	c := w.snapshot()
	if c.NATType != stun.IPv6Direct {
		c.NATType = result.NATType
	}
	defer w.current.Store(&c)
	ip := result.Mapped.Addr()
	if !netguard.PublicIPv4(ip) {
		return false
	}
	address := netip.AddrPortFrom(ip, w.bind.Port()).String()
	for _, ep := range c.Endpoints {
		if ep.Address == address {
			return false
		}
	}
	c.Endpoints = append([]signaling.Endpoint{{Address: address, Mode: netguard.IPv4}}, c.Endpoints...)
	return true
}

func trigger(ch chan struct{}) {
	select {
	case ch <- struct{}{}:
	default:
	}
}

// One worker owns each immutable settings snapshot. A change cancels the
// entire tree, including pending HTTP reads, STUN and live PeerConnections.
func (w *rendezvousWorker) run(ctx context.Context) {
	var peers sync.WaitGroup
	defer peers.Wait()
	defer w.stop()
	stop, err := w.server.network.Subscribe(windows.AF_UNSPEC, func() { trigger(w.changed) })
	if err == nil {
		defer stop()
	}
	clock := time.NewTicker(time.Second)
	defer clock.Stop()
	periodic := time.NewTicker(45 * time.Second)
	defer periodic.Stop()
	active := make(map[string]chan struct{})
	var revision uint64
	var bucket int64
	last := time.Now()
	refresh := true
	var probe <-chan stun.Result
	var cancelProbe context.CancelFunc
	var waiters []chan struct{}
	var scheduled <-chan time.Time
	startProbe := func() {
		scheduled = nil
		probeCtx, cancel := context.WithCancel(ctx)
		cancelProbe = cancel
		results := make(chan stun.Result, 1)
		probe = results
		peers.Go(func() { defer cancel(); results <- stun.Probe(probeCtx, w.settings.STUNServers) })
	}
	signalingEnabled := w.settings.SignalURL != ""
	networkChanged := false
	defer func() {
		if cancelProbe != nil {
			cancelProbe()
		}
	}()
	for ctx.Err() == nil {
		now := time.Now()
		epoch := now.Unix() / signaling.EpochSeconds
		if networkChanged || discovery.ResumeGap(last, now) {
			// A mapping or a successful health check on the previous network
			// is no longer a useful readiness hint.
			w.server.wanMu.Lock()
			if w.server.signals == w {
				w.server.observations = wanObservations{}
			}
			w.server.wanMu.Unlock()
			networkChanged, refresh = false, true
		}
		last = now
		if refresh {
			if signalingEnabled {
				w.refreshLocal()
			}
			// A fresh channel per interface snapshot keeps late replies from
			// previous probes out of the current announcement.
			if cancelProbe != nil {
				cancelProbe()
				cancelProbe, probe = nil, nil
			}
			if len(w.settings.STUNServers) > 0 {
				// One trailing check for a burst of policy, route and resume
				// changes. Standalone mode never starts a periodic probe.
				scheduled = time.After(350 * time.Millisecond)
			}
		}
		if signalingEnabled && (refresh || bucket != epoch || revision != w.server.db.PeerRevision()) {
			rev := w.server.db.PeerRevision()
			ids, err := w.server.db.ActiveIDs()
			if err == nil {
				next := make(map[string]chan struct{})
				for _, id := range ids {
					publish := active[id]
					if publish == nil {
						publish = make(chan struct{}, 1)
						peers.Go(func() { w.peer(ctx, id, publish, time.Now) })
					}
					next[id] = publish
					trigger(publish)
				}
				if len(next) == 0 {
					w.published.Store(false)
					if len(active) != 0 {
						w.recordHealth("no_peers")
					}
				}
				active, revision, bucket = next, rev, epoch
			}
		}
		refresh = false
		select {
		case <-ctx.Done():
			return
		case <-scheduled:
			startProbe()
		case done := <-w.probeNow:
			waiters = append(waiters, done)
			if probe == nil {
				if signalingEnabled {
					w.refreshLocal()
				}
				startProbe()
			}
		case result := <-probe:
			probe, cancelProbe = nil, nil
			w.recordProbe(result)
			if signalingEnabled && w.acceptProbe(result) {
				for _, publish := range active {
					trigger(publish)
				}
			}
			for _, done := range waiters {
				close(done)
			}
			waiters = nil
		case <-clock.C:
		case <-periodic.C:
			refresh = signalingEnabled
		case <-w.server.resume:
			networkChanged = true
		case <-w.changed:
			networkChanged = true
		}
	}
}

type relayBackoff struct{ failures int }

func (b *relayBackoff) delay(err error) time.Duration {
	b.failures = min(b.failures+1, 5)
	ceiling := min(time.Second<<b.failures, 30*time.Second)
	delay := ceiling/2 + rand.N(ceiling/2)
	var httpErr *signaling.HTTPError
	if errors.As(err, &httpErr) {
		delay = max(delay, httpErr.RetryAfter)
	}
	return min(delay, 30*time.Second)
}

func pauseRelay(ctx context.Context, delay time.Duration) bool {
	timer := time.NewTimer(delay)
	defer timer.Stop()
	select {
	case <-ctx.Done():
		return false
	case <-timer.C:
		return true
	}
}

// One polling goroutine per channel. A concurrent publication can wake a
// stale long poll. The signed replay ledger is independent of this cursor.
type relayCursor struct {
	channel   string
	mu        sync.Mutex
	boot      string
	after     uint64
	interrupt context.CancelFunc
}

func (c *relayCursor) changed(boot string) bool {
	return boot != "" && c.boot != "" && boot != c.boot
}

func (c *relayCursor) posted(reply signaling.PostReply) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.changed(reply.BootID) || reply.Seq < c.after {
		c.after = 0
		if c.interrupt != nil {
			c.interrupt()
		}
	}
	if reply.BootID != "" {
		c.boot = reply.BootID
	}
}

func (c *relayCursor) poll(ctx context.Context, m *signaling.Mailbox) ([][]byte, error) {
	for attempt := 0; attempt < 2; attempt++ {
		c.mu.Lock()
		after, boot := c.after, c.boot
		poll, cancel := context.WithCancel(ctx)
		c.interrupt = cancel
		c.mu.Unlock()
		started := time.Now()
		reply, err := m.PollWithBoot(poll, c.channel, after, 25, boot)
		c.mu.Lock()
		c.interrupt = nil
		interrupted := poll.Err() != nil && ctx.Err() == nil
		cancel()
		if interrupted {
			c.mu.Unlock()
			continue
		}
		if err != nil {
			c.mu.Unlock()
			return nil, err
		}
		changed := c.changed(reply.BootID)
		if reply.BootID != "" {
			c.boot = reply.BootID
		}
		if changed && after != 0 {
			c.after = 0
			c.mu.Unlock()
			continue
		}
		c.after = reply.After
		c.mu.Unlock()
		// A proxy returning immediate empty successes cannot create a spin loop.
		if after == reply.After {
			if delay := 250*time.Millisecond - time.Since(started); delay > 0 {
				pauseRelay(ctx, delay)
			}
		}
		return reply.Messages, nil
	}
	return nil, errors.New("relay changed repeatedly")
}

func (w *rendezvousWorker) peer(parent context.Context, id string, publish chan struct{}, clock func() time.Time) {
	ctx, cancel := context.WithCancel(parent)
	defer cancel()
	db := w.server.db
	release, err := db.Track(id, cancel)
	if err != nil {
		return
	}
	defer release()
	m, err := signaling.NewMailbox(db, id, w.settings.SignalURL)
	if err != nil {
		return
	}
	defer m.Close()
	var tasks sync.WaitGroup
	defer tasks.Wait()
	var active atomic.Pointer[relayCursor]
	tasks.Go(func() {
		for ctx.Err() == nil {
			select {
			case <-ctx.Done():
				return
			case <-publish:
			}
			var retry relayBackoff
			for ctx.Err() == nil {
				c := w.snapshot()
				c.DeviceID = id
				channel, err := m.Channel(db.LocalID(), clock())
				if err != nil {
					return
				}
				signed, err := signaling.SignRendezvous(db, c)
				if err != nil {
					w.published.Store(false)
					break
				}
				receipt, err := m.PostWithReceipt(ctx, channel, signed)
				if ctx.Err() != nil {
					return
				}
				w.published.Store(err == nil)
				if err == nil {
					w.recordHealth("ok")
					if reader := active.Load(); reader != nil && reader.channel == channel {
						reader.posted(receipt)
					}
					break
				}
				w.recordHealth("unreachable")
				if !pauseRelay(ctx, retry.delay(err)) {
					return
				}
				// Coalesce refreshes received while waiting, then sign fresh.
				select {
				case <-publish:
				default:
				}
			}
		}
	})
	var bridge *p2p.Bridge
	var offerChannel string
	defer func() {
		if bridge != nil {
			bridge.Close()
		}
	}()
	var channel string
	var reader *relayCursor
	var retry relayBackoff
	for ctx.Err() == nil {
		now := clock()
		next, err := m.Channel(db.LocalID(), now)
		if err == nil && next != channel {
			if bridge != nil && channel == offerChannel {
				drainCandidates(&tasks, bridge, m, reader)
			}
			channel = next
			reader = &relayCursor{channel: channel}
			active.Store(reader)
		}
		var messages [][]byte
		if err == nil {
			// Recompute the A1 ID exactly at the bucket boundary, even during a poll.
			end := time.Unix((now.Unix()/signaling.EpochSeconds+1)*signaling.EpochSeconds, 0)
			poll, stop := context.WithDeadline(ctx, end)
			messages, err = reader.poll(poll, m)
			expired := poll.Err() != nil
			stop()
			if expired && err != nil {
				continue
			}
		}
		if ctx.Err() != nil {
			return
		}
		w.pollFailed.Store(err != nil)
		if err != nil {
			w.recordHealth("unreachable")
			if !pauseRelay(ctx, retry.delay(err)) {
				return
			}
			continue
		}
		w.recordHealth("ok")
		retry.failures = 0
		for _, wire := range messages {
			var header struct {
				Kind    string `json:"kind"`
				Content struct {
					Kind   string `json:"kind"`
					Sender string `json:"senderDeviceId"`
				} `json:"content"`
			}
			if json.Unmarshal(wire, &header) != nil {
				continue
			}
			switch header.Kind {
			case "signed_rendezvous":
				if header.Content.Kind != signaling.Query {
					continue
				}
				c, err := signaling.VerifyRendezvous(db, id, wire)
				if err == nil && c.Kind == signaling.Query {
					trigger(publish)
				}
			case "signed_signal":
				if header.Content.Sender != id {
					continue
				}
				if header.Content.Kind != "offer" {
					if bridge != nil {
						_ = bridge.Handle(wire)
					}
					continue
				}
				cfg := p2p.Config{DB: db, Peer: id, Channel: channel, Mailbox: m, STUNServers: w.settings.STUNServers, AllowOverlay: w.settings.AllowOverlay}
				if w.bind.Addr().IsLoopback() {
					cfg.LoopbackOnly = true
					cfg.STUNServers = nil
				}
				b, err := p2p.Accept(ctx, cfg, wire)
				if err != nil {
					continue
				}
				if bridge != nil {
					// Invalidate the previous permit synchronously. Its serveBridge
					// owns Close and is joined by tasks without delaying new ICE.
					bridge.Cancel()
				}
				bridge, offerChannel = b, channel
				tasks.Go(func() { w.server.serveBridge(b, id) })
			}
		}
	}
}

// The initiator cannot trickle ICE until it verifies the answer, which may
// happen after A1 rotates. Keep the old cursor only for this negotiation.
// New offers and queries always go through the current channel's reader.
func drainCandidates(tasks *sync.WaitGroup, b *p2p.Bridge, m *signaling.Mailbox, reader *relayCursor) {
	select {
	case <-b.Ready():
		return
	case <-b.Context().Done():
		return
	default:
	}
	ctx, cancel := context.WithCancel(b.Context())
	tasks.Go(func() {
		select {
		case <-b.Ready():
			cancel() // interrupt even a blocked long poll
		case <-ctx.Done():
		}
	})
	tasks.Go(func() {
		defer cancel()
		var retry relayBackoff
		for ctx.Err() == nil {
			batch, err := reader.poll(ctx, m)
			if err != nil {
				if !pauseRelay(ctx, retry.delay(err)) {
					return
				}
				continue
			}
			retry.failures = 0
			for _, wire := range batch {
				if ctx.Err() != nil {
					return
				}
				var sig signaling.SignedSignal
				if json.Unmarshal(wire, &sig) == nil && sig.Kind == "signed_signal" && sig.Content.Kind == "candidate" {
					_ = b.Handle(wire)
				}
			}
		}
	})
}
