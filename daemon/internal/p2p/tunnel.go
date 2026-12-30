package p2p

import (
	"context"
	"io"
	"net"
	"os"
	"sync"
	"time"

	"pane/daemon/internal/netguard"
	"pane/daemon/internal/scheduler"
)

// Tunnel returns the sole stream only after DTLS and route admission.
func (b *Bridge) Tunnel() (*TunnelConn, bool) {
	select {
	case <-b.ready:
		return b.tunnel, b.tunnel != nil
	default:
		return nil, false
	}
}

func (b *Bridge) IsTunnel() bool {
	_, ok := b.Tunnel()
	return ok
}

// TunnelConn presents one reliable, ordered pane-h2 DataChannel as a stream.
// The bridge context is also the close signal for both directions.
type TunnelConn struct {
	b        *Bridge
	maxChunk int
	incoming chan []byte

	readMu, writeMu sync.Mutex
	unread          []byte
	readBy, writeBy deadline
}

var _ net.Conn = (*TunnelConn)(nil)

func newTunnelConn(b *Bridge, maxChunk int) *TunnelConn {
	return &TunnelConn{
		b: b, maxChunk: maxChunk, incoming: make(chan []byte, 128),
		readBy: newDeadline(), writeBy: newDeadline(),
	}
}

func (c *TunnelConn) PeerID() string                  { return c.b.cfg.Peer }
func (c *TunnelConn) Context() context.Context        { return c.b.ctx }
func (c *TunnelConn) Connection() netguard.Connection { return c.b.guard.Snapshot() }
func (c *TunnelConn) Allowed() bool                   { return c.b.allowed() }
func (c *TunnelConn) LocalAddr() net.Addr             { return net.UDPAddrFromAddrPort(c.b.pair.local) }
func (c *TunnelConn) RemoteAddr() net.Addr            { return net.UDPAddrFromAddrPort(c.b.pair.remote) }

func (c *TunnelConn) Close() error {
	c.b.cancel()
	return nil
}

// Pion gives the callback an independent slice per message. Keep at most
// 128 frames (2 MiB) queued and never block the SCTP reader on the consumer.
func (c *TunnelConn) receive(p []byte) {
	if len(p) == 0 {
		return
	}
	if len(p) <= scheduler.MaxFrame {
		select {
		case c.incoming <- p:
			return
		default:
		}
	}
	c.b.cancel()
}

func (c *TunnelConn) Read(p []byte) (int, error) {
	c.readMu.Lock()
	defer c.readMu.Unlock()
	for {
		if c.b.ctx.Err() != nil {
			return 0, io.EOF
		}
		if c.readBy.expired() {
			return 0, os.ErrDeadlineExceeded
		}
		if len(c.unread) != 0 || len(p) == 0 {
			break
		}
		select {
		case c.unread = <-c.incoming:
		case <-c.b.ctx.Done():
		case <-c.readBy.timer.C:
		}
	}
	// Revocation also invalidates data queued before the policy change.
	if !c.Allowed() {
		c.b.cancel()
		return 0, io.EOF
	}
	n := copy(p, c.unread)
	c.unread = c.unread[n:]
	return n, nil
}

func (c *TunnelConn) Write(p []byte) (int, error) {
	c.writeMu.Lock()
	defer c.writeMu.Unlock()
	dc := c.b.dc.Load()
	written := 0
	for written < len(p) {
		if !c.Allowed() {
			c.b.cancel()
			return written, net.ErrClosed
		}
		if c.writeBy.expired() {
			return written, os.ErrDeadlineExceeded
		}
		if dc.BufferedAmount() >= highWater {
			// A notification may be left over from an earlier burst. Only
			// resume once the current backlog has reached low water.
			for dc.BufferedAmount() > lowWater {
				select {
				case <-c.b.send:
				case <-c.b.ctx.Done():
					return written, net.ErrClosed
				case <-c.writeBy.timer.C:
					if c.writeBy.expired() {
						return written, os.ErrDeadlineExceeded
					}
				}
			}
			continue
		}
		n := min(len(p)-written, c.maxChunk)
		if err := dc.Send(p[written : written+n]); err != nil {
			c.b.cancel()
			return written, net.ErrClosed
		}
		written += n
	}
	return written, nil
}

// Each direction has just one waiter. Resetting its timer updates even an
// already blocked operation. Remember the time so expiry persists after the
// first waiter consumes the timer tick.
type deadline struct {
	mu    sync.Mutex
	at    time.Time
	timer *time.Timer
}

func newDeadline() deadline {
	timer := time.NewTimer(0)
	timer.Stop()
	return deadline{timer: timer}
}

func (d *deadline) set(t time.Time) {
	d.mu.Lock()
	defer d.mu.Unlock()
	d.at = t
	if t.IsZero() {
		d.timer.Stop()
	} else {
		d.timer.Reset(time.Until(t))
	}
}

func (d *deadline) expired() bool {
	d.mu.Lock()
	defer d.mu.Unlock()
	return !d.at.IsZero() && !time.Now().Before(d.at)
}

func (c *TunnelConn) SetReadDeadline(t time.Time) error {
	c.readBy.set(t)
	return nil
}

func (c *TunnelConn) SetWriteDeadline(t time.Time) error {
	c.writeBy.set(t)
	return nil
}

func (c *TunnelConn) SetDeadline(t time.Time) error {
	c.readBy.set(t)
	c.writeBy.set(t)
	return nil
}
