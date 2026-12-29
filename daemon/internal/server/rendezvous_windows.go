package server

import (
	"context"
	"encoding/json/v2"
	"net"
	"net/netip"
	"sync"
	"sync/atomic"
	"time"

	"pane/daemon/internal/netguard"
	"pane/daemon/internal/p2p"
	"pane/daemon/internal/signaling"
	"pane/daemon/internal/store"
	"pane/daemon/internal/stun"
)

type rendezvousWorker struct {
	server    *Server
	settings  store.WANSettings
	bind      netip.AddrPort
	stop      context.CancelFunc
	connected atomic.Bool
	current   atomic.Pointer[signaling.Rendezvous]
	changed   chan struct{}
}

func (s *Server) restartSignalsLocked() {
	if s.signals != nil {
		s.signals.stop()
		s.signals = nil
	}
	if s.closed.Load() || !s.wan.Enabled || s.wan.SignalURL == "" {
		return
	}
	ctx, stop := context.WithCancel(context.Background())
	w := &rendezvousWorker{server: s, settings: s.wan, bind: s.businessListener.Addr().(*net.TCPAddr).AddrPort(), stop: stop, changed: make(chan struct{}, 1)}
	s.signals = w
	s.signalWorkers.Go(func() { w.run(ctx) })
}

func (w *rendezvousWorker) snapshot() signaling.Rendezvous {
	if c := w.current.Load(); c != nil {
		return *c
	}
	return signaling.Rendezvous{NATType: stun.Unknown}
}

func (w *rendezvousWorker) refresh(ctx context.Context) {
	endpoints, _ := netguard.DetectRemoteEndpointsForListener(w.bind, w.settings.AllowOverlay, w.settings.CustomEndpoint)
	c := signaling.Rendezvous{Kind: signaling.Announce, HostID: w.server.db.LocalID(), NATType: stun.Unknown}
	if len(w.settings.STUNServers) > 0 {
		result := stun.Probe(ctx, w.settings.STUNServers)
		c.NATType = result.NATType
		if ip := result.Mapped.Addr(); ip.Is4() && ip.IsGlobalUnicast() && !ip.IsPrivate() {
			// The STUN port is an ephemeral UDP mapping. Direct mTLS uses
			// the configured TCP listener port or an explicit custom mapping.
			address := netip.AddrPortFrom(ip, w.bind.Port()).String()
			c.Endpoints = append(c.Endpoints, signaling.Endpoint{Address: address, Mode: netguard.IPv4})
		}
	}
	for _, ep := range endpoints {
		if ep.Mode == netguard.IPv6 && ep.Label == "IPv6" {
			c.NATType = stun.IPv6Direct
		}
		if len(c.Endpoints) > 0 && c.Endpoints[0].Address == ep.Address {
			continue
		}
		c.Endpoints = append(c.Endpoints, signaling.Endpoint{Address: ep.Address, Mode: ep.Mode})
	}
	w.current.Store(&c)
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
	stop, err := netguard.WatchWindows(func() { trigger(w.changed) })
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
	refresh := true
	for ctx.Err() == nil {
		epoch := time.Now().Unix() / signaling.EpochSeconds
		if refresh {
			w.refresh(ctx)
		}
		if refresh || bucket != epoch || revision != w.server.db.PeerRevision() {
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
					w.connected.Store(false)
				}
				active, revision, bucket = next, rev, epoch
			}
		}
		refresh = false
		select {
		case <-ctx.Done():
			return
		case <-clock.C:
		case <-periodic.C:
			refresh = true
		case <-w.changed:
			refresh = true
		}
	}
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
	tasks.Go(func() {
		for {
			select {
			case <-ctx.Done():
				return
			case <-publish:
				c := w.snapshot()
				c.DeviceID = id
				channel, err := m.Channel(db.LocalID(), clock())
				if err != nil {
					continue
				}
				signed, err := signaling.SignRendezvous(db, c)
				if err != nil {
					continue
				}
				err = m.Post(ctx, channel, signed)
				if ctx.Err() == nil {
					w.connected.Store(err == nil)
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
	var after uint64
	for ctx.Err() == nil {
		now := clock()
		next, err := m.Channel(db.LocalID(), now)
		if err == nil && next != channel {
			if bridge != nil && channel == offerChannel {
				drainCandidates(&tasks, bridge, m, channel, after)
			}
			channel, after = next, 0
		}
		var messages [][]byte
		if err == nil {
			// Recompute the A1 ID exactly at the bucket boundary, even during a poll.
			end := time.Unix((now.Unix()/signaling.EpochSeconds+1)*signaling.EpochSeconds, 0)
			poll, stop := context.WithDeadline(ctx, end)
			messages, after, err = m.Poll(poll, channel, after, 25)
			expired := poll.Err() != nil
			stop()
			if expired && err != nil {
				continue
			}
		}
		if ctx.Err() != nil {
			return
		}
		w.connected.Store(err == nil)
		if err != nil {
			after = 0 // a restarted memory-only relay may reset its sequence
			select {
			case <-ctx.Done():
				return
			case <-time.After(2 * time.Second):
				continue
			}
		}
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
					bridge.Close()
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
func drainCandidates(tasks *sync.WaitGroup, b *p2p.Bridge, m *signaling.Mailbox, channel string, after uint64) {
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
		for ctx.Err() == nil {
			batch, next, err := m.Poll(ctx, channel, after, 25)
			if err != nil {
				after = 0
				select {
				case <-ctx.Done():
					return
				case <-time.After(2 * time.Second):
					continue
				}
			}
			after = next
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
