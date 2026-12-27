// Package media implements Pane v1 playback for authenticated Windows peers.
package media

import (
	"context"
	"errors"
	"io"
	"sync"
	"time"

	"pane/daemon/internal/crypto"
	"pane/daemon/internal/files"
)

var (
	ErrBusy     = errors.New("transcoder busy, wait or play a compatible original")
	ErrClosed   = errors.New("playback session closed or superseded")
	ErrSequence = errors.New("unexpected media sequence")
	ErrTarget   = errors.New("position outside source or available window")
	ErrTrack    = errors.New("unsupported media track")
	ErrMedia    = errors.New("invalid or unsupported media")
)

const maxPayload = 5 << 20 // includes headroom for base64url under scheduler.MaxMessage

type Config struct {
	MaxConcurrent   int
	IdleTimeout     time.Duration
	DisableHardware bool
	// Private, daemon-controlled parent required for session HLS.
	TempRoot string
}

// Use one engine per daemon. All authenticated connections share its limit.
type Engine struct {
	registry *files.Registry
	config   Config
	slots    chan struct{}
	probing  chan struct{}
	hardware *Encoders
	// Test observers only see resource identities, never URLs or command lines.
	observeProcess  func(string, uint32)
	observeListener func(string)
}

func New(r *files.Registry, c Config) *Engine {
	if c.MaxConcurrent < 1 {
		c.MaxConcurrent = 1
	}
	if c.IdleTimeout <= 0 {
		c.IdleTimeout = 30 * time.Second
	}
	return &Engine{registry: r, config: c, slots: make(chan struct{}, c.MaxConcurrent), probing: make(chan struct{}, 1)}
}

// Client is local negotiation state. Missing capability or bandwidth evidence
// disables stream copy. MaxBitrate is the available video+audio budget in bps.
type Client struct {
	H264, HEVC bool
	MaxBitrate int64
}

type Peer struct {
	engine   *Engine
	device   string
	client   Client
	ctx      context.Context
	cancel   context.CancelFunc
	mu       sync.Mutex
	wg       sync.WaitGroup
	calls    map[string]context.CancelFunc
	sessions map[string]*session // keyed by the connection-local playback ID
	pinsMu   sync.Mutex
	pins     map[string]*source
	aborts   chan Abort
}

// Connect binds the pin and session lifetime to a connection, not to the
// first HTTP request. Close waits for running jobs and all their I/O.
func (e *Engine) Connect(connection context.Context, device string, client Client) *Peer {
	ctx, cancel := context.WithCancel(connection)
	return &Peer{engine: e, device: device, client: client, ctx: ctx, cancel: cancel,
		calls: make(map[string]context.CancelFunc), sessions: make(map[string]*session),
		pins: make(map[string]*source), aborts: make(chan Abort, 64)}
}

func (p *Peer) Close() {
	p.mu.Lock()
	p.cancel()
	p.mu.Unlock()
	p.wg.Wait()
}

// Aborts also delivers idle revocations, e.g. while a player uses its cache.
// The transport should discard queued data and deduplicate by fileId.
func (p *Peer) Aborts() <-chan Abort { return p.aborts }

func (p *Peer) begin(ctx context.Context, id string) (context.Context, func(), error) {
	p.mu.Lock()
	defer p.mu.Unlock()
	if err := ctx.Err(); err != nil {
		return nil, nil, err
	}
	if p.ctx.Err() != nil {
		return nil, nil, context.Canceled
	}
	if p.calls[id] != nil || !crypto.ValidID(id) || p.device == "" {
		return nil, nil, crypto.ErrWire
	}
	for _, s := range p.sessions {
		if s.requestID == id {
			return nil, nil, crypto.ErrWire
		}
	}
	ctx, cancel := context.WithCancel(ctx)
	stop := context.AfterFunc(p.ctx, cancel)
	p.calls[id] = cancel
	p.wg.Add(1)
	return ctx, func() {
		p.mu.Lock()
		delete(p.calls, id)
		p.mu.Unlock()
		stop()
		cancel()
		p.wg.Done()
	}, nil
}

// Cancel handles both outstanding requests and the request which started a
// still active playback. Closing a single range must never retire the file ID.
func (p *Peer) Cancel(id string) {
	p.mu.Lock()
	defer p.mu.Unlock()
	if cancel := p.calls[id]; cancel != nil {
		cancel()
	}
	for _, s := range p.sessions {
		if s.requestID == id {
			s.cancel(context.Canceled)
		}
	}
}

type source struct {
	reader *files.VerifiedReader
	ctx    context.Context
}

// Close on a VerifiedReader retires all streams for that file ID. Keep just
// one for this grant across probe, playback, seeks, and original reads.
func (p *Peer) pin(ctx context.Context, ref Source) (*source, error) {
	if !crypto.ValidID(ref.FileID) || ref.Version.Size < 0 {
		return nil, crypto.ErrWire
	}
	p.pinsMu.Lock()
	defer p.pinsMu.Unlock()
	if ctx.Err() != nil || p.ctx.Err() != nil {
		return nil, context.Canceled
	}
	if src := p.pins[ref.FileID]; src != nil {
		if src.reader.Version() != ref.Version {
			_ = src.reader.Close()
			return nil, files.VersionMismatch
		}
		return src, src.check(ctx)
	}
	reader, err := p.engine.registry.OpenVerifiedReader(p.ctx, p.device, files.ID(ref.FileID), files.Preview, &ref.Version)
	if err != nil {
		if err == files.VersionMismatch {
			_ = p.engine.registry.Release(p.device, ref.FileID)
		}
		return nil, files.VersionMismatch
	}
	lifetime, cancel := context.WithCancelCause(p.ctx)
	src := &source{reader, lifetime}
	p.pins[ref.FileID] = src
	p.wg.Go(func() {
		// An attribute-only writer can still alter a file's timestamps.
		// Detect that even while a player is paused on already cached data.
		tick := time.NewTicker(250 * time.Millisecond)
		defer tick.Stop()
	watch:
		for {
			select {
			case <-reader.Done():
				break watch
			case <-tick.C:
				if src.check(lifetime) != nil {
					break watch
				}
			}
		}
		cancel(files.VersionMismatch)
		_ = reader.Close()
		p.pinsMu.Lock()
		delete(p.pins, ref.FileID)
		p.pinsMu.Unlock()
		if p.ctx.Err() == nil {
			select {
			case p.aborts <- abort(ref.FileID):
			default:
				p.cancel() // never silently drop invalidation
			}
		}
	})
	return src, src.check(ctx)
}

// Check even after encoding, before publishing cached/transcoded bytes. The
// zero-length ReadAt still performs both handle inspections in internal/files.
func (src *source) check(ctx context.Context) error {
	if err := context.Cause(ctx); err != nil {
		return err
	}
	if _, err := src.reader.ReadAt(nil, 0); err != nil {
		return files.VersionMismatch
	}
	return nil
}

func (p *Peer) read(ctx context.Context, req OriginalRange) (OriginalBytes, error) {
	src, err := p.pin(ctx, req.Source)
	if err != nil {
		return OriginalBytes{}, err
	}
	size := req.Version.Size
	offset := req.Offset
	if req.Kind == "tail_read" {
		offset = size - min(size, req.Length)
	}
	if req.Length <= 0 || offset < 0 || offset >= size {
		return OriginalBytes{}, io.EOF
	}
	length := min(req.Length, size-offset)
	if length > maxPayload {
		return OriginalBytes{}, ErrLimit
	}
	data := make([]byte, length)
	// Cancel between bounded reads without cancelling other consumers' pin.
	for n := 0; n < len(data); {
		if err := ctx.Err(); err != nil {
			return OriginalBytes{}, err
		}
		part := data[n:min(n+(64<<10), len(data))]
		// Reauthorize the ancestors on each new range. ReadRange uses
		// the same pin. Its context must have the lifetime of the grant.
		var got int
		if n == 0 {
			got, err = p.engine.registry.ReadRange(p.ctx, p.device, req.FileID, req.Version, offset, part)
		} else {
			got, err = src.reader.ReadAt(part, offset+int64(n))
		}
		if err != nil || got != len(part) {
			_ = src.reader.Close()
			return OriginalBytes{}, files.VersionMismatch
		}
		n += got
	}
	out := OriginalBytes{"original_bytes", req.Source, offset, crypto.Encode(data)}
	return out, src.check(ctx)
}
