// Package p2p carries scheduler frames or an mTLS stream over a single
// authenticated, ordered DataChannel. The mailbox carries only signed signaling.
package p2p

import (
	"context"
	"errors"
	"net"
	"net/netip"
	"sync"
	"sync/atomic"
	"time"

	"github.com/pion/ice/v4"
	"github.com/pion/webrtc/v4"
	"pane/daemon/internal/netguard"
	"pane/daemon/internal/scheduler"
	"pane/daemon/internal/signaling"
	"pane/daemon/internal/store"
	"pane/daemon/internal/stun"
)

const (
	schedulerLabel = "pane"
	tunnelLabel    = "pane-h2"
	lowWater       = 64 << 10
	highWater      = 256 << 10
)

type Config struct {
	DB           *store.Store
	Peer         string
	Mailbox      *signaling.Mailbox
	Channel      string
	STUNServers  []string
	AllowOverlay bool
	// LoopbackOnly disables external candidates and STUN, including on
	// machines with active Ethernet, VPN and IPv6 interfaces.
	LoopbackOnly bool
}

func iceServers(servers []string) ([]webrtc.ICEServer, error) {
	if len(servers) > 4 {
		return nil, signaling.ErrCandidate
	}
	var out []webrtc.ICEServer
	for _, server := range servers {
		addr, err := stun.Address(server)
		if err != nil {
			return nil, err
		}
		out = append(out, webrtc.ICEServer{URLs: []string{"stun:" + addr}})
	}
	return out, nil
}

type Bridge struct {
	cfg                       Config
	service                   *signaling.Service
	pc                        *webrtc.PeerConnection
	ctx                       context.Context
	cancel                    context.CancelFunc
	done, ready, send, recv   chan struct{}
	guard                     *netguard.Guard
	role, remoteRole, session string
	dc                        atomic.Pointer[webrtc.DataChannel]
	open                      sync.Once
	queue                     *scheduler.Scheduler
	tunnel                    *TunnelConn
	pair                      route
	// The current and previous A1 readers can overlap during a handshake.
	handleMu sync.Mutex
	// The candidate publisher reads these fields only after both
	// descriptions have been signed and the answer posted.
	offer, answer   signaling.SignedSignal
	localCandidates chan webrtc.ICECandidateInit
	negotiated      chan struct{}
}

func newBridge(parent context.Context, c Config, session, role string, service *signaling.Service) (*Bridge, error) {
	servers, err := iceServers(c.STUNServers)
	if err != nil {
		return nil, err
	}
	if c.LoopbackOnly && len(servers) != 0 {
		return nil, signaling.ErrCandidate
	}
	if c.Mailbox == nil || c.DB == nil || parent.Err() != nil {
		return nil, signaling.ErrSession
	}
	var settings webrtc.SettingEngine
	settings.SetICEMulticastDNSMode(ice.MulticastDNSModeDisabled)
	settings.SetSCTPMaxMessageSize(scheduler.MaxFrame)
	if c.LoopbackOnly {
		settings.SetIncludeLoopbackCandidate(true)
		settings.SetNetworkTypes([]webrtc.NetworkType{webrtc.NetworkTypeUDP4})
		settings.SetIPFilter(func(ip net.IP) bool { return ip.IsLoopback() })
		settings.SetRemoteIPFilter(func(ip net.IP) bool { return ip.IsLoopback() })
	} else {
		settings.SetNetworkTypes([]webrtc.NetworkType{webrtc.NetworkTypeUDP4, webrtc.NetworkTypeUDP6})
		settings.SetIPFilter(netguard.ICEFilter(c.AllowOverlay))
		settings.SetRemoteIPFilter(func(ip net.IP) bool { return ip.IsGlobalUnicast() && !ip.IsLoopback() })
	}
	ctx, cancel := context.WithCancel(parent)
	release, err := c.DB.Track(c.Peer, cancel)
	if err != nil {
		cancel()
		return nil, err
	}
	if !c.LoopbackOnly {
		// Subscribe before accepting any route evidence, including during ICE.
		stop, err := netguard.WatchWindows(cancel)
		if err != nil {
			cancel()
			release()
			return nil, err
		}
		untrack := release
		release = func() { stop(); untrack() }
	}
	api := webrtc.NewAPI(webrtc.WithSettingEngine(settings))
	pc, err := api.NewPeerConnection(webrtc.Configuration{ICEServers: servers})
	if err != nil {
		cancel()
		release()
		return nil, err
	}
	b := &Bridge{cfg: c, pc: pc, ctx: ctx, cancel: cancel, service: service, session: session, role: role, remoteRole: signaling.Initiator,
		guard: netguard.New(nil), done: make(chan struct{}), ready: make(chan struct{}), send: make(chan struct{}, 1), recv: make(chan struct{}, 1),
		localCandidates: make(chan webrtc.ICECandidateInit, 64), negotiated: make(chan struct{})}
	if role == signaling.Initiator {
		b.remoteRole = signaling.Responder
	}
	pc.OnConnectionStateChange(func(state webrtc.PeerConnectionState) {
		switch state {
		case webrtc.PeerConnectionStateFailed, webrtc.PeerConnectionStateClosed, webrtc.PeerConnectionStateDisconnected:
			cancel()
		}
	})
	pc.OnICECandidate(func(c *webrtc.ICECandidate) {
		if c == nil {
			return
		}
		if c.Typ == webrtc.ICECandidateTypeRelay {
			cancel()
			return
		}
		select {
		case b.localCandidates <- c.ToJSON():
		default:
			cancel()
		}
	})
	pc.OnDataChannel(func(dc *webrtc.DataChannel) {
		if role != signaling.Responder {
			cancel()
			return
		}
		b.attach(dc)
	})
	go b.run(release)
	return b, nil
}

func (b *Bridge) run(release func()) {
	var wg sync.WaitGroup
	defer close(b.done)
	defer release()
	defer func() {
		b.guard.Offline()
		_ = b.pc.GracefulClose()
		wg.Wait()
	}()
	wg.Go(b.publishCandidates)
	deadline := time.NewTimer(60 * time.Second)
	defer deadline.Stop()
	select {
	case <-b.ctx.Done():
		return
	case <-deadline.C:
		b.cancel()
		return
	case <-b.ready:
	}
	if b.tunnel != nil {
		// The stream writer owns the low-water notification in this mode.
		<-b.ctx.Done()
		return
	}
	dc := b.dc.Load()
	for {
		select {
		case <-b.ctx.Done():
			return
		case <-b.send:
			for b.ctx.Err() == nil {
				frame, ok := b.queue.Next(dc.BufferedAmount())
				if !ok {
					break
				}
				if !b.allowed() || dc.Send(frame) != nil {
					b.cancel()
					return
				}
			}
		}
	}
}

func notify(ch chan struct{}) {
	select {
	case ch <- struct{}{}:
	default:
	}
}

func (b *Bridge) attach(dc *webrtc.DataChannel) {
	if (dc.Label() != schedulerLabel && dc.Label() != tunnelLabel) || !dc.Ordered() ||
		dc.MaxRetransmits() != nil || dc.MaxPacketLifeTime() != nil || !b.dc.CompareAndSwap(nil, dc) {
		b.cancel()
		return
	}
	dc.SetBufferedAmountLowThreshold(lowWater)
	dc.OnBufferedAmountLow(func() { notify(b.send) })
	dc.OnClose(b.cancel)
	dc.OnError(func(error) { b.cancel() })
	dc.OnOpen(b.authenticate)
	dc.OnMessage(func(m webrtc.DataChannelMessage) {
		if m.IsString {
			b.cancel()
			return
		}
		// Pion can deliver the first message before the OnOpen goroutine runs.
		b.authenticate()
		if !b.allowed() {
			b.cancel()
			return
		}
		if b.tunnel != nil {
			b.tunnel.receive(m.Data)
			return
		}
		if err := b.queue.Receive(m.Data); err != nil {
			if !errors.Is(err, scheduler.ErrCanceled) {
				b.cancel()
			}
			return
		}
		notify(b.recv)
	})
}

type route struct {
	local, remote netip.AddrPort
	adapter       netip.Addr
	types         netguard.SelectedPair
}

func selected(pair *webrtc.ICECandidatePair) (route, error) {
	if pair == nil || pair.Local == nil || pair.Remote == nil ||
		pair.Local.Typ == webrtc.ICECandidateTypeRelay || pair.Remote.Typ == webrtc.ICECandidateTypeRelay {
		return route{}, signaling.ErrCandidate
	}
	l, r := pair.Local, pair.Remote
	types := netguard.SelectedPair{LocalType: l.Typ.String(), RemoteType: r.Typ.String()}
	local, err := netip.ParseAddr(l.Address)
	remote, e := netip.ParseAddr(r.Address)
	if err != nil || e != nil || !types.Direct() || l.Port == 0 || r.Port == 0 {
		return route{}, signaling.ErrCandidate
	}
	// A reflexive address describes the mapping. Inspect the physical
	// adapter from the same selected-pair snapshot as the mapped tuple.
	adapter := local
	if types.LocalType == "srflx" || types.LocalType == "prflx" {
		adapter, err = netip.ParseAddr(l.RelatedAddress)
		if err != nil {
			return route{}, signaling.ErrCandidate
		}
	}
	return route{local: netip.AddrPortFrom(local.Unmap(), l.Port), remote: netip.AddrPortFrom(remote.Unmap(), r.Port),
		adapter: adapter.Unmap(), types: types}, nil
}

func (b *Bridge) current() (route, error) {
	pair, err := b.pc.SCTP().Transport().ICETransport().GetSelectedCandidatePair()
	if err != nil {
		return route{}, err
	}
	return selected(pair)
}

func (b *Bridge) authenticate() {
	b.open.Do(func() {
		dtls := b.pc.SCTP().Transport()
		if err := b.service.VerifyHandshakeDTLSFingerprint(b.session, b.remoteRole, dtls.GetRemoteCertificate()); err != nil {
			b.cancel()
			return
		}
		dtls.ICETransport().OnSelectedCandidatePairChange(func(*webrtc.ICECandidatePair) { b.cancel() })
		pair, err := b.current()
		if err != nil {
			b.cancel()
			return
		}
		if !b.guard.AdmitICE(b.ctx, pair.adapter, pair.remote.Addr(), pair.types, b.cfg.AllowOverlay, b.cfg.LoopbackOnly) {
			b.cancel()
			return
		}
		size := min(b.pc.SCTP().GetCapabilities().MaxMessageSize, scheduler.MaxFrame)
		if size == 0 {
			size = scheduler.MaxFrame
		}
		if b.dc.Load().Label() == tunnelLabel {
			b.tunnel = newTunnelConn(b, int(size))
		} else {
			b.queue, err = scheduler.New(scheduler.Config{MaxMessageSize: int(size), ControlSlots: 32, PlaybackSlots: 16, TransferSlots: 8, Low: lowWater, High: highWater})
			if err != nil {
				b.cancel()
				return
			}
		}
		b.pair = pair
		close(b.ready)
	})
}

func (b *Bridge) allowed() bool {
	select {
	case <-b.ready:
	default:
		return false
	}
	permit, ok := b.guard.Permit()
	if !ok || permit.Err() != nil || b.ctx.Err() != nil {
		return false
	}
	pair, err := b.current()
	return err == nil && pair == b.pair
}

func (b *Bridge) Context() context.Context { return b.ctx }
func (b *Bridge) Cancel()                  { b.cancel() }
func (b *Bridge) Ready() <-chan struct{}   { return b.ready }
func (b *Bridge) Done() <-chan struct{}    { return b.done }
func (b *Bridge) Close()                   { b.cancel(); <-b.done }

func (b *Bridge) Send(m scheduler.Message) error {
	if !b.allowed() || b.queue == nil {
		return signaling.ErrSession
	}
	if err := b.queue.Send(m); err != nil {
		return err
	}
	notify(b.send)
	return nil
}

func (b *Bridge) Receive(ctx context.Context) (scheduler.Message, error) {
	select {
	case <-ctx.Done():
		return scheduler.Message{}, ctx.Err()
	case <-b.ctx.Done():
		return scheduler.Message{}, b.ctx.Err()
	case <-b.ready:
	}
	for {
		if !b.allowed() || b.queue == nil {
			return scheduler.Message{}, signaling.ErrSession
		}
		if msg, ok := b.queue.Pop(); ok {
			return msg, nil
		}
		select {
		case <-ctx.Done():
			return scheduler.Message{}, ctx.Err()
		case <-b.ctx.Done():
			return scheduler.Message{}, b.ctx.Err()
		case <-b.recv:
		}
	}
}
