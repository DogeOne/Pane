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
	MaxConcurrent int
	// Maximum bytes held by the live HLS playlist. Zero selects 128 MiB.
	HLSWindowBytes  int
	IdleTimeout     time.Duration
	DisableHardware bool
	// Private, daemon-controlled parent required for session HLS.
	TempRoot  string
	FFmpegDir string
	// BeginPlayback holds a power request through the entire session,
	// including pauses between pulls. It must return a matching release.
	BeginPlayback func() (release func(), err error)
}

// Use one engine per daemon. All authenticated connections share its limit.
type Engine struct {
	registry               *files.Registry
	config                 Config
	toolsMu                sync.RWMutex // protects config.FFmpegDir during desktop rediscovery
	slots                  chan struct{}
	probing                chan struct{}
	hardware               *Encoders
	pinsMu                 sync.Mutex
	pins                   map[grantKey]*source
	thumbnails, filmstrips *previewCache
	// Test observers only see resource identities, never URLs or command lines.
	observeProcess  func(string, uint32)
	observeListener func(string)
}

func New(r *files.Registry, c Config) *Engine {
	if c.MaxConcurrent < 1 {
		c.MaxConcurrent = 1
	}
	if c.HLSWindowBytes <= 0 {
		c.HLSWindowBytes = 128 << 20
	}
	if c.IdleTimeout <= 0 {
		c.IdleTimeout = 30 * time.Second
	}
	return &Engine{registry: r, config: c, pins: make(map[grantKey]*source),
		thumbnails: newPreviewCache(512, 64<<20), filmstrips: newPreviewCache(64, 32<<20),
		slots: make(chan struct{}, c.MaxConcurrent), probing: make(chan struct{}, 1)}
}

// Client is local negotiation state. Missing capability or bandwidth evidence
// disables stream copy. MaxBitrate is the available video+audio budget in bps.
type Client struct {
	H264, HEVC bool
	MaxBitrate int64
}

type Peer struct {
	engine      *Engine
	device      string
	client      Client
	ctx         context.Context
	cancel      context.CancelFunc
	mu          sync.Mutex
	wg          sync.WaitGroup
	calls       map[string]context.CancelFunc
	startOrder  uint64
	latestOrder map[string]uint64
	preparing   map[*pendingStart]struct{}
	sessions    map[string]*session // keyed by the connection-local playback ID
	aborts      chan Abort
}

// Connect scopes playback and individual requests to this connection. A
// device may have several live peers using the same registry grant.
func (e *Engine) Connect(connection context.Context, device string, client Client) *Peer {
	ctx, cancel := context.WithCancel(connection)
	p := &Peer{engine: e, device: device, client: client, ctx: ctx, cancel: cancel,
		calls: make(map[string]context.CancelFunc), sessions: make(map[string]*session), preparing: make(map[*pendingStart]struct{}),
		latestOrder: make(map[string]uint64), aborts: make(chan Abort, 64)}
	p.wg.Go(func() {
		<-ctx.Done()
		p.releaseGrants()
	})
	return p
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
	for prep := range p.preparing {
		if prep.requestID == id {
			prep.stop(ErrClosed)
		}
	}
	if cancel := p.calls[id]; cancel != nil {
		cancel()
	}
	for _, s := range p.sessions {
		if s.requestID == id {
			s.cancel(context.Canceled)
		}
	}
}

type grantKey struct{ device, id string }

// A peer keeps an idle reference across ordinary range reads. A terminal
// release drops it once all concurrent requests and players have drained.
type grantOwner struct {
	users   int
	release bool
}

type source struct {
	key         grantKey
	ctx         context.Context
	cancel      context.CancelCauseFunc
	ready, done chan struct{}
	// Published together on ready. The engine owns one shared reader.
	reader *files.VerifiedReader
	err    error
	// Protected by Engine.pinsMu.
	owners  map[*Peer]*grantOwner
	retired bool
}

// The files registry shares a single writer-excluding pin per device and
// file ID. Its lifetime cannot be tied to the peer that happened to open it.
func (p *Peer) pin(ctx context.Context, ref Source) (*source, error) {
	if !crypto.ValidID(ref.FileID) || ref.Version.Size < 0 {
		return nil, crypto.ErrWire
	}
	if err := context.Cause(ctx); err != nil {
		return nil, err
	}
	e := p.engine
	key := grantKey{p.device, ref.FileID}
	e.pinsMu.Lock()
	if p.ctx.Err() != nil {
		e.pinsMu.Unlock()
		return nil, context.Canceled
	}
	src := e.pins[key]
	if src == nil {
		life, cancel := context.WithCancelCause(context.Background())
		src = &source{key: key, ctx: life, cancel: cancel, ready: make(chan struct{}),
			done: make(chan struct{}), owners: make(map[*Peer]*grantOwner)}
		e.pins[key] = src
		go e.openSource(src, ref.Version)
	}
	if src.retired {
		e.pinsMu.Unlock()
		return nil, files.VersionMismatch
	}
	if src.owners[p] == nil {
		src.owners[p] = &grantOwner{}
	}
	src.owners[p].users++
	e.pinsMu.Unlock()

	var err error
	select {
	case <-ctx.Done():
		err = context.Cause(ctx)
	case <-p.ctx.Done():
		err = context.Canceled
	case <-src.ready:
		switch {
		case src.err != nil:
			err = src.err
		case src.reader.Version() != ref.Version:
			_ = e.registry.Release(p.device, ref.FileID)
			err = files.VersionMismatch
		default:
			err = src.check(ctx)
		}
	}
	if err != nil {
		p.unpin(src, context.Cause(ctx) == ErrClosed)
		return nil, err
	}
	return src, nil
}

// Called with pinsMu. Keep a retiring grant in the map through actual
// handle closure. Never wait for a share check or reader while locked.
func (p *Peer) releaseLocked(src *source) bool {
	owner := src.owners[p]
	if owner == nil || !owner.release || owner.users != 0 {
		return false
	}
	delete(src.owners, p)
	if len(src.owners) != 0 || p.engine.pins[src.key] != src {
		return false
	}
	src.retired = true
	src.cancel(ErrClosed)
	return true
}

func (p *Peer) unpin(src *source, terminal bool) {
	e := p.engine
	e.pinsMu.Lock()
	owner := src.owners[p]
	owner.users--
	owner.release = owner.release || terminal
	closing := p.releaseLocked(src)
	e.pinsMu.Unlock()
	if closing {
		<-src.done
	}
}

func (p *Peer) releaseGrants() {
	e := p.engine
	e.pinsMu.Lock()
	var closing []*source
	for _, src := range e.pins {
		if owner := src.owners[p]; owner != nil {
			owner.release = true
			if p.releaseLocked(src) {
				closing = append(closing, src)
			}
		}
	}
	e.pinsMu.Unlock()
	for _, src := range closing {
		<-src.done
	}
}

func (e *Engine) openSource(src *source, version files.FileVersion) {
	defer close(src.done)
	key := src.key
	reader, err := e.registry.OpenSharedReader(key.device, key.id, files.Preview, version)
	if err != nil {
		if err == files.VersionMismatch {
			_ = e.registry.Release(key.device, key.id)
		}
		src.err = files.VersionMismatch
		src.cancel(src.err)
		e.pinsMu.Lock()
		delete(e.pins, key)
		e.pinsMu.Unlock()
		close(src.ready)
		return
	}
	src.reader = reader
	close(src.ready)
	tick := time.NewTicker(250 * time.Millisecond)
	defer tick.Stop()
watch:
	for {
		select {
		case <-reader.Done():
			break watch
		case <-src.ctx.Done():
			break watch
		case <-tick.C:
			if src.check(src.ctx) != nil {
				break watch
			}
		}
	}
	src.cancel(files.VersionMismatch)
	_ = reader.Close()
	e.pinsMu.Lock()
	delete(e.pins, key)
	if !src.retired {
		for peer := range src.owners {
			if peer.ctx.Err() != nil {
				continue
			}
			select {
			case peer.aborts <- abort(key.id):
			default:
				peer.cancel()
			}
		}
	}
	e.pinsMu.Unlock()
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

// The caller owns the pin until the response has been delivered.
func (p *Peer) read(ctx context.Context, src *source, req OriginalRange) (OriginalBytes, error) {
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
		var err error
		if n == 0 {
			got, err = p.engine.registry.ReadRange(src.ctx, p.device, req.FileID, req.Version, offset, part)
		} else {
			got, err = src.reader.ReadAt(part, offset+int64(n))
		}
		if err != nil || got != len(part) {
			_ = p.engine.registry.Release(p.device, req.FileID)
			return OriginalBytes{}, files.VersionMismatch
		}
		n += got
	}
	out := OriginalBytes{"original_bytes", req.Source, offset, crypto.Encode(data)}
	return out, src.check(ctx)
}
