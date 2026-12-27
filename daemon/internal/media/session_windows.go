package media

import (
	"context"
	"crypto/rand"
	"fmt"
	"sync"
	"sync/atomic"
	"time"

	"pane/daemon/internal/crypto"
)

const seekDelay = 65 * time.Millisecond

// A superseded probe can hand its grant to a start using the same file ID.
var errSuperseded = fmt.Errorf("newer playback accepted: %w", ErrClosed)

type pendingStart struct {
	playbackID, requestID, fileID string
	order                         uint64
	stop                          context.CancelCauseFunc
	done                          chan struct{}
}

type session struct {
	peer                      *Peer
	id, playbackID, requestID string
	req                       StartPlayback
	ctx                       context.Context
	cancel                    context.CancelCauseFunc
	done                      chan struct{}
	initial                   chan any
	frames                    chan fragment
	// During the debounce interval the player still refers to the last
	// published session. Accept additional seeks from it until publication.
	seekingFrom string
	info        Info

	// Producer fields. A published init/playlist commits the encoder choice.
	src        *source
	encoder    string
	inputStart int64
	published  atomic.Bool
	final      fragment

	mu       sync.Mutex
	timeline Timeline
	starts   []int64
	hlsWindow
	idle    *time.Timer
	pulling sync.Mutex
	next    int64
	eos     bool
}

func (p *Peer) lookup(playbackID, id string) *session {
	p.mu.Lock()
	defer p.mu.Unlock()
	if s := p.sessions[playbackID]; s != nil && s.id == id && s.published.Load() && s.ctx.Err() == nil {
		return s
	}
	return nil
}

// SourceID lets the transport invalidate queued segment responses by grant.
func (p *Peer) SourceID(playbackID, id string) string {
	if s := p.lookup(playbackID, id); s != nil {
		return s.req.FileID
	}
	return ""
}

func (p *Peer) Stop(playbackID string) {
	p.mu.Lock()
	var pending []*pendingStart
	for prep := range p.preparing {
		if prep.playbackID == playbackID {
			prep.stop(ErrClosed)
			pending = append(pending, prep)
		}
	}
	s := p.sessions[playbackID]
	if s != nil {
		s.cancel(ErrClosed)
	}
	p.mu.Unlock()
	if s != nil {
		<-s.done
	}
	for _, prep := range pending {
		<-prep.done
	}
}

// StopSession cannot stop a newer playback even when requests race.
func (p *Peer) StopSession(playbackID, id string) error {
	p.mu.Lock()
	s := p.sessions[playbackID]
	if s == nil || s.id != id {
		p.mu.Unlock()
		return ErrClosed
	}
	s.cancel(ErrClosed)
	p.mu.Unlock()
	<-s.done
	return nil
}

// Mode is local state for the controller. The v1 segment schema has no
// mode field, and a requested audio_only may have required video encoding.
func (p *Peer) Mode(playbackID, sessionID string) (string, error) {
	s := p.lookup(playbackID, sessionID)
	if s == nil {
		return "", ErrClosed
	}
	if s.encoder == "copy" {
		return "audio_only", nil
	}
	return "transcode", nil
}

func (p *Peer) start(ctx context.Context, playbackID, requestID string, req StartPlayback) (any, func(), error) {
	if !crypto.ValidID(playbackID) || !validQuality(req.Quality) {
		return nil, nil, crypto.ErrWire
	}
	p.mu.Lock()
	old := p.sessions[playbackID]
	if old == nil && len(p.engine.slots) == cap(p.engine.slots) {
		p.mu.Unlock()
		return nil, nil, ErrBusy
	}
	p.startOrder++
	order := p.startOrder
	ctx, stop := context.WithCancelCause(ctx)
	prep := &pendingStart{playbackID: playbackID, requestID: requestID, fileID: req.FileID, order: order, stop: stop, done: make(chan struct{})}
	p.preparing[prep] = struct{}{}
	p.mu.Unlock()
	defer func() {
		stop(nil)
		p.mu.Lock()
		delete(p.preparing, prep)
		close(prep.done)
		p.mu.Unlock()
	}()

	// Validate before cancelling a previous valid request, including during
	// debounce. Metadata is immutable and only reused on the very same pin.
	src, err := p.pin(ctx, req.Source)
	if err != nil {
		return nil, nil, err
	}
	var info Info
	if old != nil && old.src == src && old.req.Source == req.Source {
		info = old.info
	} else {
		probeCtx, cancel := context.WithTimeout(ctx, min(15*time.Second, p.engine.config.IdleTimeout))
		info, err = p.engine.inspect(probeCtx, src)
		// The probe may have timed out while the parent request is live.
		// Only a same-grant replacement inherits a superseded probe.
		cause := context.Cause(probeCtx)
		cancel()
		if cause != nil {
			p.unpin(src, cause != errSuperseded)
			return nil, nil, cause
		}
	}
	if err == nil && (req.Target < 0 || req.Target >= info.DurationMs) {
		err = ErrTarget
	}
	if err == nil {
		_, err = selectTracks(info, req)
	}
	if err != nil {
		p.unpin(src, context.Cause(ctx) == ErrClosed)
		return nil, nil, err
	}
	p.mu.Lock()
	return p.replace(ctx, playbackID, requestID, req, "", src, info, order)
}

// replace takes ownership of one source reference. It requires p.mu and
// drops it after installing the successor.
func (p *Peer) replace(ctx context.Context, playbackID, requestID string, req StartPlayback, from string, src *source, info Info, order uint64) (any, func(), error) {
	old := p.sessions[playbackID]
	if p.ctx.Err() != nil || ctx.Err() != nil || order < p.latestOrder[playbackID] {
		p.mu.Unlock()
		p.unpin(src, context.Cause(ctx) == ErrClosed)
		if ctx.Err() != nil {
			return nil, nil, context.Cause(ctx)
		}
		return nil, nil, ErrClosed
	}
	// Record only validated replacements. This watermark must outlive the
	// session, even if the new player is cancelled before a stale probe exits.
	p.latestOrder[playbackID] = order
	for prep := range p.preparing {
		if prep.playbackID == playbackID && prep.order < order {
			if prep.fileID == req.FileID {
				prep.stop(errSuperseded)
			} else {
				prep.stop(ErrClosed)
			}
		}
	}
	if old != nil {
		old.cancel(ErrClosed)
	}
	lifetime, cancel := context.WithCancelCause(p.ctx)
	s := &session{peer: p, id: rand.Text(), playbackID: playbackID, requestID: requestID, req: req,
		seekingFrom: from, src: src, info: info,
		ctx: lifetime, cancel: cancel, done: make(chan struct{}), initial: make(chan any, 1),
		frames: make(chan fragment), next: 1}
	p.sessions[playbackID] = s
	p.wg.Go(func() { s.run(old) })
	p.mu.Unlock()

	// Keep only the cancellation and completion signals through delivery.
	// A stalled response must not retain the session's whole HLS window.
	done := s.done
	abortStart := func() {
		cancel(ErrClosed)
		<-done
	}
	select {
	case <-ctx.Done():
		abortStart()
		return nil, nil, context.Cause(ctx)
	case <-s.done:
		return nil, nil, context.Cause(lifetime)
	case result := <-s.initial:
		if err := s.check(ctx); err != nil {
			abortStart()
			return nil, nil, err
		}
		// A newer start can win while the first response is being checked.
		p.mu.Lock()
		current := p.sessions[playbackID] == s && p.latestOrder[playbackID] == order && s.ctx.Err() == nil
		p.mu.Unlock()
		if !current {
			return nil, nil, ErrClosed
		}
		return result, abortStart, nil
	}
}

// Wait for the entire chain of superseded jobs, even if this start was
// itself cancelled. No successor can acquire a slot before its predecessor's
// Wait, listener shutdown and spool cleanup have finished.
func (s *session) run(old *session) {
	defer func() {
		p := s.peer
		p.mu.Lock()
		next := p.sessions[s.playbackID]
		handoff := next != nil && next != s && next.src == s.src
		p.mu.Unlock()
		// Only a successor on the same pin inherits this player's grant.
		// A published session owns it through teardown, even if the encoder
		// exits before the transport can report a failed start response.
		cause := context.Cause(s.ctx)
		terminal := s.published.Load() || cause == ErrClosed ||
			cause == context.Canceled || cause == context.DeadlineExceeded
		p.unpin(s.src, terminal && !handoff)
		// A concurrent Stop must join the grant release as well as the job.
		p.mu.Lock()
		if p.sessions[s.playbackID] == s {
			delete(p.sessions, s.playbackID)
		}
		close(s.done)
		p.mu.Unlock()
	}()
	if old != nil {
		<-old.done
	}
	select {
	case <-s.ctx.Done():
		return
	case <-time.After(seekDelay):
	}
	e := s.peer.engine
	if begin := e.config.BeginPlayback; begin != nil {
		release, err := begin()
		if err != nil {
			s.cancel(err)
			return
		}
		defer release()
	}
	select {
	case e.slots <- struct{}{}:
	default:
		s.cancel(ErrBusy)
		return
	}
	s.idle = time.AfterFunc(e.config.IdleTimeout, func() { s.cancel(context.DeadlineExceeded) })
	defer s.idle.Stop()
	err := s.produce()
	<-e.slots
	if err != nil {
		s.cancel(err)
		return
	}
	if s.req.Delivery.Format == "fmp4" {
		if err = s.send(s.final); err != nil {
			return
		}
		s.final = fragment{}
	} else {
		s.mu.Lock()
		s.eos = true
		s.mu.Unlock()
	}
	// Release the encoder slot at EOF. The client's local seek window and
	// the HLS objects remain available until Stop, disconnect or inactivity.
	<-s.ctx.Done()
}

func (s *session) check(ctx context.Context) error {
	if err := context.Cause(ctx); err != nil {
		return err
	}
	if err := context.Cause(s.ctx); err != nil {
		return err
	}
	if err := s.src.check(ctx); err != nil {
		return err
	}
	s.idle.Reset(s.peer.engine.config.IdleTimeout)
	return context.Cause(s.ctx)
}

func (s *session) publish(out any) {
	s.published.Store(true)
	s.initial <- out
}

func (s *session) send(frame fragment) error {
	select {
	case <-s.ctx.Done():
		return context.Cause(s.ctx)
	case s.frames <- frame:
		return nil
	}
}

func (s *session) pull(ctx context.Context, n int64) (FMP4Segment, error) {
	if !s.pulling.TryLock() {
		return FMP4Segment{}, ErrSequence
	}
	defer s.pulling.Unlock()
	if s.req.Delivery.Format != "fmp4" || s.next != n || s.eos {
		return FMP4Segment{}, ErrSequence
	}
	if err := s.check(ctx); err != nil {
		return FMP4Segment{}, err
	}
	select {
	case <-ctx.Done():
		// A cancelled sequential pull cannot safely skip a fragment.
		s.cancel(ctx.Err())
		return FMP4Segment{}, ctx.Err()
	case <-s.ctx.Done():
		return FMP4Segment{}, context.Cause(s.ctx)
	case frame := <-s.frames:
		s.mu.Lock()
		s.timeline.SegmentStart = max(s.req.Target, min(frame.start, s.timeline.Duration))
		s.timeline.WindowEnd = max(s.timeline.WindowEnd, min(frame.end, s.timeline.Duration))
		s.starts = append(s.starts, s.timeline.SegmentStart)
		t := s.timeline
		s.mu.Unlock()
		s.next++
		s.eos = frame.last
		out := FMP4Segment{"fmp4_segment", s.id, n, "media", frame.last, t, crypto.Encode(frame.data)}
		if err := s.check(ctx); err != nil {
			s.cancel(err)
			return FMP4Segment{}, err
		}
		return out, nil
	}
}

// Position reports the player's playhead, independently of how far ahead
// data has been generated or pulled. Never trust a peer-supplied duration.
func (p *Peer) Position(playbackID, sessionID string, ms int64) (Position, error) {
	s := p.lookup(playbackID, sessionID)
	if s == nil {
		return Position{}, ErrClosed
	}
	return s.position(ms, false)
}

func (s *session) position(ms int64, seek bool) (Position, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if err := s.check(s.ctx); err != nil {
		return Position{}, err
	}
	t := &s.timeline
	if ms < t.WindowStart || ms > t.WindowEnd || ms == t.WindowEnd && ms != t.Duration {
		return Position{}, ErrTarget
	}
	forward := ms > t.Position
	t.Position = ms
	t.SegmentStart = t.WindowStart
	if len(s.starts) > 0 {
		t.SegmentStart = s.starts[0]
	}
	for _, start := range s.starts {
		if start > ms {
			break
		}
		t.SegmentStart = start
	}
	if s.req.Delivery.Format == "hls" {
		if seek {
			// Only downloads started after this seek can consume its target
			// and later segments. Earlier segments are behind the playhead.
			s.consumed = make(map[string]bool)
		}
		if forward {
			s.wakeProducerLocked()
		}
	}
	return Position{"position", s.id, *t}, nil
}

// Seek reuses locally buffered positions. Only out-of-window targets start
// another job. A quality change is a new StartPlayback at the saved position.
func (p *Peer) Seek(ctx context.Context, playbackID, sessionID, requestID string, ms int64) (any, error) {
	ctx, end, err := p.begin(ctx, requestID)
	if err != nil {
		return nil, err
	}
	defer end()
	p.mu.Lock()
	s := p.sessions[playbackID]
	if s == nil || sessionID == "" || s.ctx.Err() != nil {
		p.mu.Unlock()
		return nil, ErrClosed
	}
	if s.published.Load() {
		if s.id != sessionID {
			p.mu.Unlock()
			return nil, ErrClosed
		}
		pos, err := s.position(ms, true)
		if err != ErrTarget {
			p.mu.Unlock()
			if err != nil {
				return nil, err
			}
			return pos, nil
		}
	} else if s.seekingFrom != sessionID {
		p.mu.Unlock()
		return nil, ErrClosed
	}
	if ms < 0 || ms >= s.info.DurationMs {
		p.mu.Unlock()
		return nil, ErrTarget
	}
	req := s.req
	req.Target = ms
	p.engine.pinsMu.Lock()
	s.src.owners[p].users++
	p.engine.pinsMu.Unlock()
	p.startOrder++
	result, _, err := p.replace(ctx, playbackID, requestID, req, sessionID, s.src, s.info, p.startOrder)
	return result, err
}
