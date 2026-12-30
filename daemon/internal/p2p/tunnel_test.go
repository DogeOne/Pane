package p2p

import (
	"bytes"
	"context"
	"crypto/rand"
	"errors"
	"io"
	"net"
	"net/netip"
	"os"
	"testing"
	"time"

	"github.com/pion/webrtc/v4"
	"pane/daemon/internal/scheduler"
	"pane/daemon/internal/signaling"
)

func TestSelectedReflexiveAdapter(t *testing.T) {
	for _, typ := range []webrtc.ICECandidateType{webrtc.ICECandidateTypeSrflx, webrtc.ICECandidateTypePrflx} {
		pair := &webrtc.ICECandidatePair{
			Local:  &webrtc.ICECandidate{Typ: typ, Address: "203.0.113.1", Port: 4567, RelatedAddress: "192.168.1.8"},
			Remote: &webrtc.ICECandidate{Typ: webrtc.ICECandidateTypeHost, Address: "198.51.100.1", Port: 9876},
		}
		r, err := selected(pair)
		check(t, err)
		if r.adapter != netip.MustParseAddr("192.168.1.8") || r.local != netip.MustParseAddrPort("203.0.113.1:4567") {
			t.Fatal(typ, r)
		}
		pair.Local.RelatedAddress = ""
		if _, err := selected(pair); !errors.Is(err, signaling.ErrCandidate) {
			t.Fatal("missing adapter accepted", typ, err)
		}
	}
}

func TestTunnelChannelParameters(t *testing.T) {
	pc, err := webrtc.NewPeerConnection(webrtc.Configuration{})
	check(t, err)
	defer pc.Close()
	for _, tc := range []struct {
		label string
		opts  *webrtc.DataChannelInit
	}{
		{"unknown", nil},
		{tunnelLabel, &webrtc.DataChannelInit{Ordered: new(false)}},
		{tunnelLabel, &webrtc.DataChannelInit{MaxRetransmits: new(uint16(0))}},
		{tunnelLabel, &webrtc.DataChannelInit{MaxPacketLifeTime: new(uint16(1))}},
	} {
		dc, err := pc.CreateDataChannel(tc.label, tc.opts)
		check(t, err)
		ctx, cancel := context.WithCancel(t.Context())
		b := &Bridge{ctx: ctx, cancel: cancel}
		b.attach(dc)
		if ctx.Err() == nil || b.dc.Load() != nil {
			t.Errorf("accepted invalid channel %+v", tc)
		}
		cancel()
	}
}

func TestTunnelReceiveBounds(t *testing.T) {
	for _, oversized := range []bool{true, false} {
		ctx, cancel := context.WithCancel(t.Context())
		c := newTunnelConn(&Bridge{ctx: ctx, cancel: cancel}, scheduler.MaxFrame)
		if oversized {
			c.receive(make([]byte, scheduler.MaxFrame+1))
		} else {
			for range 128 {
				c.receive([]byte{1})
			}
			if ctx.Err() != nil || len(c.incoming) != 128 {
				t.Fatal("premature overflow")
			}
			c.receive([]byte{1})
		}
		if ctx.Err() == nil {
			t.Error("unbounded receive")
		}
		cancel()
	}
}

func requireTunnel(t *testing.T, b *Bridge) *TunnelConn {
	t.Helper()
	c, ok := b.Tunnel()
	if !ok || !b.IsTunnel() || !c.Allowed() || c.Connection().State != "loopback" || c.PeerID() != b.cfg.Peer ||
		b.queue != nil || b.dc.Load().BufferedAmountLowThreshold() != lowWater {
		t.Fatal("invalid tunnel")
	}
	if b.Send(scheduler.Message{}) == nil {
		t.Fatal("scheduler send on tunnel")
	}
	if _, err := b.Receive(t.Context()); err == nil {
		t.Fatal("scheduler receive on tunnel")
	}
	for _, addr := range []net.Addr{c.LocalAddr(), c.RemoteAddr()} {
		if udp, ok := addr.(*net.UDPAddr); !ok || !udp.IP.IsLoopback() || udp.Port == 0 {
			t.Fatal(addr)
		}
	}
	return c
}

func checkTimeout(t *testing.T, err error) {
	t.Helper()
	var ne net.Error
	if !errors.Is(err, os.ErrDeadlineExceeded) || !errors.As(err, &ne) || !ne.Timeout() {
		t.Fatalf("expected timeout, got %v", err)
	}
}

func TestTunnelLoopback(t *testing.T) {
	a, b := loopbackBridges(t, DialTunnel)
	left, right := requireTunnel(t, a), requireTunnel(t, b)
	if left.LocalAddr().String() != right.RemoteAddr().String() || left.RemoteAddr().String() != right.LocalAddr().String() {
		t.Fatal("incorrect selected pair addresses")
	}
	check(t, left.SetDeadline(time.Now().Add(-time.Second)))
	buf := make([]byte, 1)
	_, err := left.Read(buf)
	checkTimeout(t, err)
	n, err := left.Write(buf)
	checkTimeout(t, err)
	if n != 0 {
		t.Fatal("wrote after deadline")
	}
	check(t, left.SetDeadline(time.Time{}))
	check(t, left.SetReadDeadline(time.Now().Add(30*time.Millisecond)))
	_, err = left.Read(buf)
	checkTimeout(t, err)
	check(t, left.SetReadDeadline(time.Time{}))

	// Concurrent, differently sized writes force fragmentation in both
	// directions. A short first read leaves a partial frame on each side.
	x, y := make([]byte, 768<<10+17), make([]byte, 640<<10+31)
	rand.Read(x)
	rand.Read(y)
	written := make(chan error, 2)
	send := func(c *TunnelConn, p []byte) {
		n, err := c.Write(p)
		if err == nil && n != len(p) {
			err = io.ErrShortWrite
		}
		written <- err
	}
	go send(left, x)
	go send(right, y)
	for c, want := range map[*TunnelConn][]byte{left: y, right: x} {
		got := make([]byte, len(want))
		_, err = io.ReadFull(c, got[:7])
		check(t, err)
		_, err = io.ReadFull(c, got[7:])
		check(t, err)
		if !bytes.Equal(got, want) {
			t.Fatal("stream reordered or corrupted")
		}
	}
	check(t, <-written)
	check(t, <-written)
	check(t, left.Close())
	check(t, left.Close())
	if n, err := left.Write(buf); n != 0 || !errors.Is(err, net.ErrClosed) {
		t.Fatal(n, err)
	}
	check(t, right.SetReadDeadline(time.Now().Add(3*time.Second)))
	if n, err := right.Read(buf); n != 0 || !errors.Is(err, io.EOF) {
		t.Fatal("expected EOF", n, err)
	}
}

func TestTunnelBackpressure(t *testing.T) {
	a, b := loopbackBridges(t, DialTunnel)
	c := requireTunnel(t, a)
	// Stall the peer's SCTP reader so its receive window fills. The sender
	// must stop at high water even though Write has much more to send.
	resume := make(chan struct{})
	defer close(resume)
	b.dc.Load().OnMessage(func(webrtc.DataChannelMessage) { <-resume })
	payload := make([]byte, 4<<20)
	type result struct {
		n   int
		err error
	}
	writes := make(chan result, 2)
	write := func() {
		n, err := c.Write(payload)
		writes <- result{n, err}
	}
	go write()
	dc := a.dc.Load()
	until := time.Now().Add(4 * time.Second)
	for dc.BufferedAmount() < highWater {
		if time.Now().After(until) {
			t.Fatal("sender did not reach high water")
		}
		time.Sleep(time.Millisecond)
	}
	check(t, c.SetWriteDeadline(time.Now().Add(100*time.Millisecond)))
	r := <-writes
	checkTimeout(t, r.err)
	if r.n <= 0 || r.n >= len(payload) || r.n%scheduler.MaxFrame != 0 || dc.BufferedAmount() >= highWater+scheduler.MaxFrame {
		t.Fatal("unexpected partial write or backlog", r.n, dc.BufferedAmount())
	}
	check(t, c.SetWriteDeadline(time.Time{}))
	go write()
	go write()
	reads := make(chan error, 2)
	for range 2 {
		go func() { _, err := c.Read(make([]byte, 1)); reads <- err }()
	}
	select {
	case <-writes:
		t.Fatal("write passed a stalled peer")
	case <-time.After(30 * time.Millisecond):
	}
	check(t, c.Close())
	for range 2 {
		select {
		case r := <-writes:
			if !errors.Is(r.err, net.ErrClosed) {
				t.Fatal(r)
			}
		case <-time.After(time.Second):
			t.Fatal("write still blocked")
		}
		select {
		case err := <-reads:
			if !errors.Is(err, io.EOF) {
				t.Fatal(err)
			}
		case <-time.After(time.Second):
			t.Fatal("read still blocked")
		}
	}
}

func TestTunnelInvalidation(t *testing.T) {
	for _, mode := range []string{"text", "second channel", "revoke"} {
		t.Run(mode, func(t *testing.T) {
			a, b := loopbackBridges(t, DialTunnel)
			c := requireTunnel(t, b)
			switch mode {
			case "text":
				check(t, a.dc.Load().SendText("invalid"))
			case "second channel":
				_, err := a.pc.CreateDataChannel(schedulerLabel, nil)
				check(t, err)
			case "revoke":
				check(t, b.cfg.DB.RevokeDevice(c.PeerID()))
				if c.Context().Err() == nil {
					t.Fatal("revocation did not cancel tunnel synchronously")
				}
			}
			select {
			case <-b.Done():
			case <-time.After(3 * time.Second):
				t.Fatal("bridge still open")
			}
			if c.Allowed() || b.pc.ConnectionState() != webrtc.PeerConnectionStateClosed {
				t.Fatal("invalidated peer still allowed")
			}
		})
	}
}
