package server

import (
	"context"
	"crypto/rand"
	"encoding/json/v2"
	"errors"
	"net"
	"net/http"
	"net/http/httptest"
	"net/netip"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"pane/daemon/internal/files"
	"pane/daemon/internal/media"
	"pane/daemon/internal/netguard"
	"pane/daemon/internal/p2p"
	"pane/daemon/internal/scheduler"
	"pane/daemon/internal/signaling"
	"pane/daemon/internal/signalrelay"
	"pane/daemon/internal/store"
	"pane/daemon/internal/stun"
)

func localSTUN(t *testing.T) string {
	t.Helper()
	conn, err := net.ListenUDP("udp4", &net.UDPAddr{IP: net.IPv4(127, 0, 0, 1)})
	must(t, err)
	done := make(chan struct{})
	go func() {
		defer close(done)
		for {
			var req [20]byte
			n, from, err := conn.ReadFromUDP(req[:])
			if err != nil {
				return
			}
			if n != 20 || !from.IP.IsLoopback() {
				continue
			}
			// Binding success with a MAPPED-ADDRESS of 203.0.113.44:12345.
			req[0], req[3] = 1, 12
			_, _ = conn.WriteToUDP(append(req[:], 0, 1, 0, 8, 0, 1, 0x30, 0x39, 203, 0, 113, 44), from)
		}
	}()
	t.Cleanup(func() { conn.Close(); <-done })
	return "stun:" + conn.LocalAddr().String()
}

func rendezvousPhone(t *testing.T, host *Server, origin string) (*store.Store, *signaling.Mailbox) {
	t.Helper()
	return rendezvousDevice(t, host, origin, "phone")
}

func rendezvousDevice(t *testing.T, host *Server, origin, id string) (*store.Store, *signaling.Mailbox) {
	t.Helper()
	phone, err := store.Open(filepath.Join(t.TempDir(), "phone.db"), id)
	must(t, err)
	t.Cleanup(func() { phone.Close() })
	key := make([]byte, 32)
	rand.Read(key)
	hostID := host.db.LocalID()
	must(t, host.db.Pair(id, phone.Identity().SPKI(), key, time.Now()))
	must(t, phone.Pair(hostID, host.db.Identity().SPKI(), key, time.Now()))
	m, err := signaling.NewMailbox(phone, hostID, origin)
	must(t, err)
	t.Cleanup(m.Close)
	return phone, m
}

// Follow the offer's channel until the handshake completes, even if the
// phone's current rendezvous channel changes in the meantime.
func dialPhone(t *testing.T, ctx context.Context, cfg p2p.Config, cursor uint64) *p2p.Bridge {
	t.Helper()
	b, err := p2p.Dial(ctx, cfg)
	must(t, err)
	return awaitPhone(t, ctx, cfg, cursor, b)
}

func awaitPhone(t *testing.T, ctx context.Context, cfg p2p.Config, cursor uint64, b *p2p.Bridge) *p2p.Bridge {
	t.Helper()
	t.Cleanup(b.Close)
	for {
		select {
		case <-b.Ready():
			return b
		case <-b.Done():
			t.Fatal("closed during negotiation")
		default:
			batch, next, err := cfg.Mailbox.Poll(ctx, cfg.Channel, cursor, 1)
			must(t, err)
			cursor = next
			for _, wire := range batch {
				var sig signaling.SignedSignal
				if json.Unmarshal(wire, &sig) == nil && sig.Kind == "signed_signal" && sig.Content.SenderDeviceID == cfg.Peer {
					must(t, b.Handle(wire))
				}
			}
		}
	}
}

func TestRendezvousWorker(t *testing.T) {
	ctx, stop := context.WithTimeout(t.Context(), 20*time.Second)
	defer stop()
	var polls atomic.Int32
	relay := signalrelay.New(signalrelay.Config{})
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Query().Get("wait") == "25" {
			polls.Add(1)
			defer polls.Add(-1)
		}
		relay.ServeHTTP(w, r)
	}))
	defer srv.Close()
	dir := t.TempDir()
	host, a := launch(t, dir)
	defer func() { host.Close() }()
	phone, m := rendezvousPhone(t, host, srv.URL)
	hostID := host.db.LocalID()
	var channel string
	var cursor uint64
	read := func() [][]byte {
		t.Helper()
		ch, err := m.Channel(hostID, time.Now())
		must(t, err)
		if channel != ch {
			channel, cursor = ch, 0
		}
		messages, next, err := m.Poll(ctx, ch, cursor, 1)
		must(t, err)
		cursor = next
		return messages
	}
	announce := func(want string) signaling.Rendezvous {
		t.Helper()
		for ctx.Err() == nil {
			for _, wire := range read() {
				if !strings.Contains(string(wire), signaling.Announce) {
					continue
				}
				c, err := signaling.VerifyRendezvous(phone, hostID, wire)
				must(t, err)
				if c.DeviceID != "phone" || c.HostID != hostID || c.NATType != "unknown" || len(c.Endpoints) != 1 || c.Endpoints[0].Address != want {
					t.Fatal(c)
				}
				return c
			}
		}
		t.Fatal(ctx.Err())
		return signaling.Rendezvous{}
	}
	awaitPoll := func(want bool) {
		t.Helper()
		deadline := time.Now().Add(3 * time.Second)
		for (polls.Load() > 0) != want {
			if time.Now().After(deadline) {
				t.Fatal("poll count", polls.Load(), want)
			}
			time.Sleep(10 * time.Millisecond)
		}
	}
	w := store.WANSettings{Enabled: true, SignalURL: srv.URL, CustomEndpoint: "home.example:44771"}
	_, err := a.UpdateWAN(ctx, w)
	must(t, err)
	first := announce(w.CustomEndpoint)
	awaitPoll(true)
	status, err := a.WANStatus(ctx)
	must(t, err)
	if !status.SignalConnected || status.NATType != "unknown" || !host.remoteAccess().SignalConnected {
		t.Fatal(status)
	}
	query, err := signaling.SignRendezvous(phone, signaling.Rendezvous{Kind: signaling.Query, HostID: hostID, DeviceID: "phone"})
	must(t, err)
	must(t, m.Post(ctx, channel, query))
	second := announce(w.CustomEndpoint)
	if first.Nonce == second.Nonce {
		t.Fatal("cached query reply")
	}
	host.Resume()
	announce(w.CustomEndpoint)
	w.CustomEndpoint = "new.example:443"
	_, err = a.UpdateWAN(ctx, w)
	must(t, err)
	announce(w.CustomEndpoint)
	w.Enabled = false
	_, err = a.UpdateWAN(ctx, w)
	must(t, err)
	awaitPoll(false)
	if r := host.remoteAccess(); r.SignalConnected || r.SignalURL != "" || r.Enabled {
		t.Fatal(r)
	}
	w.Enabled = true
	_, err = a.UpdateWAN(ctx, w)
	must(t, err)
	announce(w.CustomEndpoint)
	w.SignalURL = ""
	_, err = a.UpdateWAN(ctx, w)
	must(t, err)
	awaitPoll(false)
	w.SignalURL = srv.URL
	_, err = a.UpdateWAN(ctx, w)
	must(t, err)
	announce(w.CustomEndpoint)
	awaitPoll(true)
	must(t, host.Close())
	awaitPoll(false)
	host, _ = launch(t, dir)
	announce(w.CustomEndpoint)
	awaitPoll(true)

	// Use the same A1 cursor for the phone's Pion negotiation and its
	// rendezvous traffic, just as the production host does.
	b := dialPhone(t, ctx, p2p.Config{DB: phone, Peer: hostID, Mailbox: m, Channel: channel, LoopbackOnly: true}, cursor)
	ping := scheduler.Message{Version: 1, MessageID: "m", RequestID: "r", Lane: scheduler.Control, Payload: []byte(`{"kind":"ping","nonce":"ping","sentAt":"2026-12-27T00:00:00Z"}`)}
	must(t, b.Send(ping))
	pong, err := b.Receive(ctx)
	must(t, err)
	if pong.RequestID != "r" || !strings.Contains(string(pong.Payload), `"kind":"pong"`) {
		t.Fatal(string(pong.Payload))
	}
	// A valid transport session grants no access to an unshared directory.
	stat := scheduler.Message{Version: 1, MessageID: "stat", RequestID: "denied", Lane: scheduler.Control,
		Payload: []byte(`{"kind":"stat","target":{"shareId":"unshared","relativePath":"secret.txt"}}`)}
	must(t, b.Send(stat))
	denied, err := b.Receive(ctx)
	must(t, err)
	if denied.RequestID != "denied" || !strings.Contains(string(denied.Payload), `"kind":"file_error"`) {
		t.Fatal(string(denied.Payload))
	}
	must(t, host.db.RevokeDevice("phone"))
	awaitPoll(false)
	select {
	case <-b.Done():
	case <-time.After(5 * time.Second):
		t.Fatal("remote did not close after revoke")
	}
}

// Run the production peer loop with a controlled A1 clock. The handshake and
// message lifetimes still use real time, and all sockets use loopback.
func startTestPeer(t *testing.T, handler http.Handler, clock func() time.Time) (*Server, *store.Store, *signaling.Mailbox) {
	t.Helper()
	srv := httptest.NewServer(handler)
	t.Cleanup(srv.Close)
	host, _ := launch(t, t.TempDir())
	phone, m := rendezvousPhone(t, host, srv.URL)
	w := &rendezvousWorker{server: host, settings: store.WANSettings{Enabled: true, SignalURL: srv.URL}, bind: host.businessListener.Addr().(*net.TCPAddr).AddrPort()}
	ctx, cancel := context.WithCancel(t.Context())
	done := make(chan struct{})
	go func() { defer close(done); w.peer(ctx, "phone", nil, clock) }()
	t.Cleanup(func() {
		cancel()
		select {
		case <-done:
		case <-time.After(3 * time.Second):
			t.Error("peer and its polling tasks did not exit")
		}
	})
	return host, phone, m
}

func TestAbortedBridgeResponse(t *testing.T) {
	// Neither a late error status nor a late body may reach the bridge.
	w := &bridgeResponse{}
	must(t, w.SetWriteDeadline(time.Now().Add(-time.Second)))
	w.WriteHeader(http.StatusInternalServerError)
	if n, err := w.Write([]byte("late response")); n != 0 || err != context.Canceled {
		t.Fatalf("write after interrupt = %d, %v", n, err)
	}
}

func TestBridgeCancelMedia(t *testing.T) {
	ctx, stop := context.WithTimeout(t.Context(), 25*time.Second)
	defer stop()
	now := time.Now().Add(5 * time.Minute)
	host, phone, m := startTestPeer(t, signalrelay.New(signalrelay.Config{}), func() time.Time { return now })
	root := t.TempDir()
	syntheticMP4(t, filepath.Join(root, "movie.mp4"), "2")
	must(t, host.registry.Add("movies", root, files.Permissions{Stat: true, Preview: true}))
	entry, err := host.registry.Stat("phone", files.Path("movies", "movie.mp4"))
	must(t, err)
	// Hold startup after tracking and probing the file, before any response
	// can be queued. Release it only after a control ping proves the server
	// has handled the preceding cancel on the same ordered channel.
	started, resume := make(chan struct{}), make(chan struct{})
	unblock := sync.OnceFunc(func() { close(resume) })
	defer unblock()
	tool, err := exec.LookPath("ffmpeg.exe")
	must(t, err)
	host.mu.Lock()
	host.engine = media.New(host.registry, media.Config{TempRoot: host.dir, FFmpegDir: filepath.Dir(tool), BeginPlayback: func() (func(), error) {
		close(started)
		<-resume
		return nil, context.Canceled
	}})
	host.mu.Unlock()
	hostID := host.db.LocalID()
	channel, err := m.Channel(hostID, now)
	must(t, err)
	b := dialPhone(t, ctx, p2p.Config{DB: phone, Peer: hostID, Mailbox: m, Channel: channel, LoopbackOnly: true}, 0)
	send := func(lane, id string, payload any) {
		t.Helper()
		data, err := json.Marshal(payload)
		must(t, err)
		must(t, b.Send(scheduler.Message{Version: 1, MessageID: id, RequestID: id, Lane: lane, Payload: data}))
	}
	send(scheduler.Playback, "play", media.StartPlayback{
		Kind: "start_playback", Source: media.Source{FileID: entry.FileID, Version: entry.Version},
		Mode: "transcode", Quality: "480p", AudioTrack: "none", SubtitleTrack: "none", Delivery: media.FMP4(),
	})
	select {
	case <-started:
	case <-b.Done():
		t.Fatal("bridge closed before playback")
	case <-ctx.Done():
		t.Fatal(ctx.Err())
	}
	host.mu.Lock()
	var peer *client
	for _, c := range host.clients {
		peer = c
	}
	host.mu.Unlock()
	if peer == nil {
		t.Fatal("missing active peer")
	}
	peer.outputMu.Lock()
	tracked := peer.outputs["play"]
	interrupted := make(chan struct{})
	if tracked != nil {
		interrupt := tracked.interrupt
		tracked.interrupt = sync.OnceFunc(func() { interrupt(); close(interrupted) })
	}
	peer.outputMu.Unlock()
	if tracked == nil {
		t.Fatal("playback request not in flight")
	}
	send(scheduler.Control, "cancel", media.Cancel{Kind: "cancel", Target: "play"})
	send(scheduler.Control, "ping", map[string]string{"kind": "ping", "nonce": "n", "sentAt": "2026-12-27T00:00:00Z"})
	pong, err := b.Receive(ctx)
	must(t, err)
	if pong.RequestID != "ping" {
		t.Fatal("unexpected delivery", pong.RequestID)
	}
	select {
	case <-interrupted:
	default:
		t.Fatal("cancel did not interrupt the tracked playback request")
	}
	unblock()
	peer.requests.Wait()
	if host.power.Active() != 0 {
		t.Fatal("playback lease leaked")
	}
	send(scheduler.Control, "stat", map[string]any{"kind": "stat", "target": map[string]string{"shareId": "movies", "relativePath": "movie.mp4"}})
	reply, err := b.Receive(ctx)
	must(t, err)
	var fresh files.Entry
	must(t, json.Unmarshal(reply.Payload, &fresh))
	if reply.RequestID != "stat" || fresh.Version != entry.Version {
		t.Fatal("stat failed after cancel", reply.RequestID, fresh)
	}
}

func TestRendezvousEpochRollover(t *testing.T) {
	ctx, stop := context.WithTimeout(t.Context(), 12*time.Second)
	defer stop()
	epoch := time.Duration(signaling.EpochSeconds) * time.Second
	boundary := time.Now().Truncate(epoch).Add(2 * epoch)
	var rolled atomic.Bool
	clock := func() time.Time {
		if rolled.Load() {
			return boundary
		}
		return boundary.Add(-time.Second)
	}
	relay := signalrelay.New(signalrelay.Config{})
	var posts, oldPolls atomic.Int32
	var offerPath string
	newPoll := make(chan struct{}, 1)
	handler := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodPost {
			// Only the two peers use this mailbox. Advance the host clock
			// when it posts its answer, before it resumes the polling loop.
			switch posts.Add(1) {
			case 1:
				offerPath = r.URL.Path
			case 2:
				rolled.Store(true)
			}
		}
		if rolled.Load() && r.URL.Query().Get("wait") == "25" {
			if r.URL.Path == offerPath {
				oldPolls.Add(1)
				defer oldPolls.Add(-1)
			} else {
				trigger(newPoll)
			}
		}
		relay.ServeHTTP(w, r)
	})
	host, phone, m := startTestPeer(t, handler, clock)
	hostID := host.db.LocalID()
	old, err := m.Channel(hostID, clock())
	must(t, err)
	b, err := p2p.Dial(ctx, p2p.Config{DB: phone, Peer: hostID, Mailbox: m, Channel: old, LoopbackOnly: true})
	must(t, err)
	defer b.Close()
	// No initiator candidate can be posted before Handle(answer). Wait
	// until the host has actually started its N+1 long poll first.
	select {
	case <-newPoll:
	case <-ctx.Done():
		t.Fatal("no new epoch poll")
	}
	var cursor uint64
	var candidate []byte
	var nonce string
	for candidate == nil || nonce == "" {
		batch, next, err := m.Poll(ctx, old, cursor, 1)
		must(t, err)
		cursor = next
		for _, wire := range batch {
			var sig signaling.SignedSignal
			must(t, json.Unmarshal(wire, &sig))
			switch sig.Content.Kind {
			case "answer":
				must(t, b.Handle(wire))
			case "candidate":
				if sig.Content.SenderDeviceID == hostID {
					candidate = wire
				} else {
					nonce = sig.Content.Nonce
				}
			}
		}
	}
	// Withhold the host candidate to rule out a successful connection
	// from peer-reflexive discovery alone. The signed late candidate must
	// have reached the host's durable verification ledger.
	until := time.Now().Add(3 * time.Second)
	for {
		seen, err := host.db.Seen("phone", nonce, time.Now())
		must(t, err)
		if seen {
			break
		}
		if time.Now().After(until) {
			t.Fatal("host dropped the old-channel ICE candidate after rollover")
		}
		time.Sleep(10 * time.Millisecond)
	}
	must(t, b.Handle(candidate))
	select {
	case <-b.Ready():
	case <-b.Done():
		t.Fatal("handshake closed")
	case <-ctx.Done():
		t.Fatal(ctx.Err())
	}
	must(t, b.Send(scheduler.Message{Version: 1, MessageID: "m", RequestID: "r", Lane: scheduler.Control, Payload: []byte(`{"kind":"ping","nonce":"n","sentAt":"2026-12-27T00:00:00Z"}`)}))
	pong, err := b.Receive(ctx)
	must(t, err)
	if pong.RequestID != "r" {
		t.Fatal(pong)
	}
	until = time.Now().Add(2 * time.Second)
	for oldPolls.Load() != 0 {
		if time.Now().After(until) {
			t.Fatal("old poll survived successful handshake")
		}
		time.Sleep(10 * time.Millisecond)
	}
}

func TestSTUNDoesNotOverrideLocalAuthority(t *testing.T) {
	w := &rendezvousWorker{bind: netip.MustParseAddrPort("127.0.0.1:44771")}
	w.current.Store(&signaling.Rendezvous{NATType: stun.IPv6Direct, Endpoints: []signaling.Endpoint{{Mode: netguard.IPv4, Address: "home.example:443"}}})
	for _, ip := range []string{"100.64.0.0", "100.127.255.255", "127.0.0.1", "169.254.1.2", "10.0.1.1", "224.0.0.1", "::1"} {
		if w.acceptProbe(stun.Result{NATType: stun.Cone, Mapped: netip.AddrPortFrom(netip.MustParseAddr(ip), 3456)}) {
			t.Fatal(ip)
		}
	}
	r := stun.Result{NATType: stun.Cone, Mapped: netip.MustParseAddrPort("203.0.113.1:9999")}
	if !w.acceptProbe(r) || w.acceptProbe(r) {
		t.Fatal("publish only new hints")
	}
	got := w.snapshot()
	if got.NATType != stun.IPv6Direct || len(got.Endpoints) != 2 || got.Endpoints[0].Address != "203.0.113.1:44771" || got.Endpoints[1].Address != "home.example:443" {
		t.Fatal(got)
	}
}

func TestAnnounceBeforeSTUN(t *testing.T) {
	conn, err := net.ListenUDP("udp4", &net.UDPAddr{IP: net.IPv4(127, 0, 0, 1)})
	must(t, err)
	defer conn.Close()
	relay := httptest.NewServer(signalrelay.New(signalrelay.Config{}))
	defer relay.Close()
	host, a := launch(t, t.TempDir())
	defer host.Close()
	phone, mail := rendezvousPhone(t, host, relay.URL)
	id := host.db.LocalID()
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	w := store.WANSettings{Enabled: true, SignalURL: relay.URL, CustomEndpoint: "home.example:443", STUNServers: []string{conn.LocalAddr().String()}}
	_, err = a.UpdateWAN(ctx, w)
	must(t, err)
	var req [20]byte
	must(t, conn.SetReadDeadline(time.Now().Add(2*time.Second)))
	_, from, err := conn.ReadFromUDP(req[:])
	must(t, err)
	var cursor uint64
	var ch string
	read := func(want int) {
		t.Helper()
		for {
			channel, err := mail.Channel(id, time.Now())
			must(t, err)
			if channel != ch {
				ch = channel
				cursor = 0
			}
			batch, after, err := mail.Poll(ctx, ch, cursor, 1)
			must(t, err)
			cursor = after
			for _, wire := range batch {
				c, err := signaling.VerifyRendezvous(phone, id, wire)
				must(t, err)
				if len(c.Endpoints) == want && c.Endpoints[want-1].Address == w.CustomEndpoint {
					return
				}
			}
		}
	}
	// A blocking probe would have timed out before this reply, making
	// the second announcement impossible.
	read(1)
	req[0], req[3] = 1, 12
	_, err = conn.WriteToUDP(append(req[:], 0, 1, 0, 8, 0, 1, 0x30, 0x39, 203, 0, 113, 44), from)
	must(t, err)
	read(2)
}

func TestRelaySwapResyncAndReplay(t *testing.T) {
	host, _ := launch(t, t.TempDir())
	var current atomic.Pointer[signalrelay.Relay]
	current.Store(signalrelay.New(signalrelay.Config{}))
	var gets atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method == "GET" {
			gets.Add(1)
		}
		current.Load().ServeHTTP(w, r)
	}))
	defer srv.Close()
	phone, sender := rendezvousPhone(t, host, srv.URL)
	receiver, err := signaling.NewMailbox(host.db, "phone", srv.URL)
	must(t, err)
	defer receiver.Close()
	channel, err := sender.Channel(host.db.LocalID(), time.Now())
	must(t, err)
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	cursor := &relayCursor{channel: channel}
	query := func() signaling.SignedRendezvous {
		q, err := signaling.SignRendezvous(phone, signaling.Rendezvous{Kind: signaling.Query, HostID: host.db.LocalID(), DeviceID: "phone"})
		must(t, err)
		return q
	}
	old := query()
	for range 5 {
		must(t, sender.Post(ctx, channel, old))
	}
	batch, err := cursor.poll(ctx, receiver)
	must(t, err)
	if len(batch) != 5 || cursor.after != 5 || cursor.boot == "" {
		t.Fatal(len(batch), cursor)
	}
	_, err = signaling.VerifyRendezvous(host.db, "phone", batch[0])
	must(t, err)
	previous := cursor.boot
	current.Store(signalrelay.New(signalrelay.Config{}))
	fresh := query()
	must(t, sender.Post(ctx, channel, old))
	receipt, err := sender.PostWithReceipt(ctx, channel, fresh)
	must(t, err)
	batch, err = cursor.poll(ctx, receiver)
	must(t, err)
	if len(batch) != 2 || cursor.after != 2 || cursor.boot == previous || cursor.boot != receipt.BootID || gets.Load() != 3 {
		t.Fatal(len(batch), cursor, gets.Load())
	}
	if _, err = signaling.VerifyRendezvous(host.db, "phone", batch[0]); !errors.Is(err, store.ErrReplay) {
		t.Fatal(err)
	}
	accepted, err := signaling.VerifyRendezvous(host.db, "phone", batch[1])
	must(t, err)
	if accepted.Nonce != fresh.Content.Nonce {
		t.Fatal(accepted)
	}
	// A successful POST to a legacy relay can also reveal a restart. Wake a
	// long poll even when the relay does not supply a boot header.
	receipt.BootID = ""
	receipt.Seq = 1
	cursor.posted(receipt)
	if cursor.after != 0 {
		t.Fatal(cursor)
	}
}

func TestRelayThrottlingPreservesCursor(t *testing.T) {
	host, _ := launch(t, t.TempDir())
	var gets atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gets.Add(1)
		if r.URL.Query().Get("after") != "42" {
			t.Error("lost cursor")
		}
		w.Header().Set("Retry-After", "999")
		w.WriteHeader(429)
	}))
	defer srv.Close()
	_, m := rendezvousPhone(t, host, srv.URL)
	cursor := &relayCursor{channel: strings.Repeat("a", 43), after: 42}
	_, err := cursor.poll(t.Context(), m)
	var problem *signaling.HTTPError
	var retry relayBackoff
	if !errors.As(err, &problem) || problem.Status != 429 || retry.delay(err) != 30*time.Second || cursor.after != 42 || gets.Load() != 1 {
		t.Fatal(err, cursor, gets.Load())
	}
	retry = relayBackoff{}
	for i := 1; i <= 10; i++ {
		d := retry.delay(context.DeadlineExceeded)
		maxDelay := min(time.Second<<i, 30*time.Second)
		if d < maxDelay/2 || d > maxDelay {
			t.Fatal(i, d)
		}
	}
}

func TestEmptyPollCannotMaskFailedPublication(t *testing.T) {
	host, _ := launch(t, t.TempDir())
	var gets, posts atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodPost {
			posts.Add(1)
			w.Header().Set("Retry-After", "30")
			w.WriteHeader(429)
			return
		}
		gets.Add(1)
		_, _ = w.Write([]byte(`{"messages":[]}`))
	}))
	defer srv.Close()
	rendezvousPhone(t, host, srv.URL)
	w := &rendezvousWorker{server: host, settings: store.WANSettings{Enabled: true, SignalURL: srv.URL}}
	w.current.Store(&signaling.Rendezvous{Kind: signaling.Announce, HostID: host.db.LocalID(), NATType: stun.Unknown})
	ctx, cancel := context.WithCancel(t.Context())
	done := make(chan struct{})
	publish := make(chan struct{}, 1)
	trigger(publish)
	go func() { defer close(done); w.peer(ctx, "phone", publish, time.Now) }()
	defer func() { cancel(); <-done }()
	deadline := time.Now().Add(3 * time.Second)
	for gets.Load() < 3 && time.Now().Before(deadline) {
		time.Sleep(10 * time.Millisecond)
	}
	if gets.Load() < 3 || gets.Load() > 5 || posts.Load() != 1 || w.published.Load() || w.pollFailed.Load() {
		t.Fatal(gets.Load(), posts.Load(), w.published.Load(), w.pollFailed.Load())
	}
}

func TestPeerThrottledPollRetriesSameCursor(t *testing.T) {
	var polls atomic.Int32
	throttled := make(chan time.Time, 1)
	retried := make(chan time.Time, 1)
	handler := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		n := polls.Add(1)
		if n > 1 && r.URL.Query().Get("after") != "42" {
			t.Error("throttled cursor lost")
		}
		switch n {
		case 1:
			// Even an undecryptable envelope advances the transport cursor.
			_, _ = w.Write([]byte(`{"messages":[{"seq":42}]}`))
		case 2:
			throttled <- time.Now()
			w.Header().Set("Retry-After", "2")
			w.WriteHeader(429)
		case 3:
			retried <- time.Now()
			<-r.Context().Done()
		default:
			t.Error("unexpected poll", n)
			<-r.Context().Done()
		}
	})
	now := time.Now().Add(time.Minute)
	startTestPeer(t, handler, func() time.Time { return now })
	select {
	case end := <-retried:
		if elapsed := end.Sub(<-throttled); elapsed < 2*time.Second {
			t.Fatal(elapsed)
		}
	case <-time.After(6 * time.Second):
		t.Fatal("no retry after 429")
	}
}
