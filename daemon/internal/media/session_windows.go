package media

import (
	"context"
	"crypto/rand"
	"sync"
	"sync/atomic"
	"time"

	"pane/daemon/internal/crypto"
)

const seekDelay = 65 * time.Millisecond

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
	seekingFrom    string
	sourceDuration int64

	// Producer fields. A published init/playlist commits the encoder choice.
	src       *source
	encoder   string
	published atomic.Bool
	final     fragment

	mu       sync.Mutex
	timeline Timeline
	starts   []int64
	ready    []ReadySegment
	data     map[string][]byte
	idle     *time.Timer
	pulling  sync.Mutex
	next     int64
	eos      bool
}

func (p *Peer) lookup(playbackID, id string) *session {
	p.mu.Lock()
	defer p.mu.Unlock()
	if s := p.sessions[playbackID]; s != nil && s.id == id && s.published.Load() && s.ctx.Err() == nil {
		return s
	}
	return nil
}

func (p *Peer) Stop(playbackID string) {
	p.mu.Lock()
	s := p.sessions[playbackID]
	if s != nil {
		s.cancel(ErrClosed)
	}
	p.mu.Unlock()
	if s != nil {
		<-s.done
	}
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

func (p *Peer) start(ctx context.Context, playbackID, requestID string, req StartPlayback) (any, error) {
	if !crypto.ValidID(playbackID) || !validQuality(req.Quality) || req.Target < 0 || req.Target >= crypto.MaxSafeInteger {
		return nil, crypto.ErrWire
	}
	p.mu.Lock()
	old := p.sessions[playbackID]
	if old != nil && old.published.Load() && old.req.Source == req.Source && req.Target >= old.sourceDuration {
		p.mu.Unlock()
		return nil, ErrTarget
	}
	return p.replace(ctx, playbackID, requestID, req, "", 0)
}

// replace requires p.mu and drops it after installing the successor.
func (p *Peer) replace(ctx context.Context, playbackID, requestID string, req StartPlayback, from string, duration int64) (any, error) {
	if p.ctx.Err() != nil || ctx.Err() != nil {
		p.mu.Unlock()
		return nil, context.Canceled
	}
	old := p.sessions[playbackID]
	if old != nil {
		old.cancel(ErrClosed)
	}
	lifetime, cancel := context.WithCancelCause(p.ctx)
	s := &session{peer: p, id: rand.Text(), playbackID: playbackID, requestID: requestID, req: req,
		seekingFrom: from, sourceDuration: duration,
		ctx: lifetime, cancel: cancel, done: make(chan struct{}), initial: make(chan any, 1),
		frames: make(chan fragment), next: 1}
	p.sessions[playbackID] = s
	p.wg.Go(func() { s.run(old) })
	p.mu.Unlock()

	select {
	case <-ctx.Done():
		cancel(ctx.Err())
		<-s.done
		return nil, ctx.Err()
	case <-s.done:
		return nil, context.Cause(lifetime)
	case result := <-s.initial:
		if err := s.check(ctx); err != nil {
			cancel(err)
			<-s.done
			return nil, err
		}
		return result, nil
	}
}

// Wait for the entire chain of superseded jobs, even if this start was
// itself cancelled. No successor can acquire a slot before its predecessor's
// Wait, listener shutdown and spool cleanup have finished.
func (s *session) run(old *session) {
	defer func() {
		p := s.peer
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
	return s.position(ms)
}

func (s *session) position(ms int64) (Position, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if err := s.check(s.ctx); err != nil {
		return Position{}, err
	}
	t := &s.timeline
	if ms < t.WindowStart || ms > t.WindowEnd || ms == t.WindowEnd && ms != t.Duration {
		return Position{}, ErrTarget
	}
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
		pos, err := s.position(ms)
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
	if ms < 0 || ms >= s.sourceDuration {
		p.mu.Unlock()
		return nil, ErrTarget
	}
	req := s.req
	req.Target = ms
	return p.replace(ctx, playbackID, requestID, req, sessionID, s.sourceDuration)
}
