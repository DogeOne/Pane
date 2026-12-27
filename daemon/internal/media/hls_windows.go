package media

import (
	"bufio"
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"time"

	"golang.org/x/sys/windows"
	"pane/daemon/internal/crypto"
	"pane/daemon/internal/files"
)

// Use the segment muxer's completion records and standalone MPEG-TS objects.
// It writes the first CSV start as zero even on fractional seeks, so read
// the actual first video PES PTS. The muxer adds one second to both tracks
// to keep AAC priming positive without independently shifting each segment.
func transportSpan(data []byte, end int64) (int64, int64, error) {
	first := -int64(1)
	if len(data)%188 != 0 {
		return 0, 0, ErrMedia
	}
	for len(data) >= 188 {
		packet := data[:188]
		data = data[188:]
		if packet[0] != 0x47 {
			return 0, 0, ErrMedia
		}
		if packet[1]&0x40 == 0 || packet[3]&0x10 == 0 {
			continue
		}
		offset := 4
		if packet[3]&0x20 != 0 {
			offset += 1 + int(packet[4])
		}
		if offset+14 > len(packet) {
			continue
		}
		pes := packet[offset:]
		if be.Uint32(pes)>>8 != 1 || pes[7]&0x80 == 0 || pes[8] < 5 {
			continue
		}
		b := pes[9:]
		pts := int64(b[0]&14)<<29 | int64(b[1])<<22 | int64(b[2]&254)<<14 | int64(b[3])<<7 | int64(b[4])>>1
		switch {
		case pes[3]&0xf0 == 0xe0 && first < 0:
			first = (pts+45)/90 - 1000
		case pes[3]&0xe0 == 0xc0:
			// Our AAC output is 48 kHz, 1024 samples per ADTS frame.
			// pes_payload_size=0 emits one access unit per PES.
			end = max(end, (pts+1920+45)/90-1000)
		}
	}
	if first < 0 {
		return 0, 0, ErrMedia
	}
	return first, end, nil
}

// A muxer may flush the list immediately before closing the output file.
// Require writer exclusion on the generated spool object as well, so no
// segment can be published between those operations.
func readPart(ctx context.Context, path string) ([]byte, error) {
	name, err := windows.UTF16PtrFromString(path)
	if err != nil {
		return nil, ErrTool
	}
	for {
		h, err := windows.CreateFile(name, windows.GENERIC_READ, windows.FILE_SHARE_READ, nil, windows.OPEN_EXISTING, windows.FILE_FLAG_OPEN_REPARSE_POINT, 0)
		if err == windows.ERROR_SHARING_VIOLATION {
			select {
			case <-ctx.Done():
				return nil, context.Cause(ctx)
			case <-time.After(5 * time.Millisecond):
				continue
			}
		}
		if err != nil {
			return nil, ErrTool
		}
		f := os.NewFile(uintptr(h), "HLS segment")
		defer f.Close()
		var data []byte
		err = collect(&data, maxPayload)(f)
		return data, err
	}
}

func (s *session) hls(before, after []string) (err error) {
	e := s.peer.engine
	if !filepath.IsAbs(e.config.TempRoot) {
		return ErrTool
	}
	dir, err := os.MkdirTemp(e.config.TempRoot, "pane-hls-")
	if err != nil {
		return ErrTool
	}
	defer func() {
		if os.RemoveAll(dir) != nil {
			err = ErrTool
		}
	}()
	// The child only sees the service's private output pattern.
	after = append(after, "-f", "segment", "-segment_time", "1", "-segment_format", "mpegts",
		"-segment_format_options", "mpegts_copyts=1:avoid_negative_ts=disabled:pes_payload_size=0",
		"-initial_offset", "1", "-avoid_negative_ts", "disabled", "-segment_list", "pipe:1", "-segment_list_type", "csv",
		filepath.Join(dir, "part%d.ts"))
	s.hlsWindow = hlsWindow{data: make(map[string][]byte), consumed: make(map[string]bool), reading: make(map[string]int)}
	gated := pacedInput{s.src.reader, s}
	return e.feed(s.ctx, s.src, gated, "ffmpeg", before, after, func(r io.Reader) error {
		scanner := bufio.NewScanner(r)
		completed := false
		for n := 0; scanner.Scan(); n++ {
			fields := strings.Split(scanner.Text(), ",")
			name := fmt.Sprintf("part%d.ts", n)
			if len(fields) != 3 || fields[0] != name {
				return ErrMedia
			}
			end, ok := millis(fields[2])
			if !ok {
				return ErrMedia
			}
			// Never accept a list-supplied pathname. Publish a complete,
			// immutable snapshot so a GET cannot race a writer or cleanup.
			path := filepath.Join(dir, name)
			data, err := readPart(s.ctx, path)
			if err != nil {
				return err
			}
			if os.Remove(path) != nil {
				return ErrTool
			}
			start, end, err := transportSpan(data, end)
			if err != nil || n == 0 && !s.validFirst(start) {
				return ErrMedia
			}
			completed = true
			if err = s.appendHLS(data, start, end); err != nil {
				return err
			}
		}
		if scanner.Err() != nil || !completed {
			return ErrMedia
		}
		return nil
	})
}

// Window fields are protected by session.mu. Only completed GETs and
// segments skipped by the playhead are eligible for eviction.
type hlsWindow struct {
	ready     []ReadySegment
	data      map[string][]byte
	consumed  map[string]bool
	reading   map[string]int
	liveBytes int
	nextID    uint64
	blocked   chan struct{}
}

func (w *hlsWindow) wakeProducerLocked() {
	if w.blocked != nil {
		close(w.blocked)
		w.blocked = nil
	}
}

// SegmentStart is the start of the segment covering the last accepted
// playhead. Re-evaluate on every wake, including after a rewind.
func (s *session) evictableLocked(part ReadySegment) bool {
	id := part.SegmentID
	return s.reading[id] == 0 && (s.consumed[id] || part.Start < s.timeline.SegmentStart)
}

type pacedInput struct {
	*files.VerifiedReader
	session *session
}

// Propagate pressure through the loopback feeder. FFmpeg can drain packets
// it has buffered, but cannot keep filling its private spool while stalled.
func (r pacedInput) ReadAt(b []byte, off int64) (int, error) {
	s := r.session
	s.mu.Lock()
	blocked := s.blocked
	s.mu.Unlock()
	if blocked != nil {
		select {
		case <-blocked:
		case <-s.ctx.Done():
			return 0, context.Cause(s.ctx)
		}
	}
	return r.VerifiedReader.ReadAt(b, off)
}

func (s *session) appendHLS(data []byte, start, end int64) error {
	if err := s.src.check(s.ctx); err != nil {
		return err
	}
	limit := s.peer.engine.config.HLSWindowBytes
	if len(data) > limit {
		return ErrLimit
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	start += s.req.Target
	end = min(s.timeline.Duration, s.req.Target+end)
	if end <= start || len(s.ready) > 0 && start <= s.ready[len(s.ready)-1].Start {
		return ErrMedia
	}
	// Commit evictions and insertion atomically, so observers never see an
	// empty playlist or a gap while a slow consumer holds the oldest item.
	evicted := false
	for {
		live := s.liveBytes + len(data)
		drop := 0
		for live > limit || len(s.ready)-drop >= 4096 {
			part := s.ready[drop]
			if !s.evictableLocked(part) {
				break
			}
			live -= len(s.data[part.SegmentID])
			drop++
		}
		if live <= limit && len(s.ready)-drop < 4096 {
			for _, old := range s.ready[:drop] {
				delete(s.data, old.SegmentID)
				delete(s.consumed, old.SegmentID)
			}
			s.ready = s.ready[drop:]
			s.starts = s.starts[drop:]
			s.liveBytes = live
			evicted = drop > 0
			break
		}
		s.blocked = make(chan struct{})
		wake := s.blocked
		s.mu.Unlock()
		select {
		case <-s.ctx.Done():
		case <-wake:
		}
		s.mu.Lock()
		if err := context.Cause(s.ctx); err != nil {
			return err
		}
	}
	id := fmt.Sprintf("s%d", s.nextID)
	s.nextID++
	s.data[id] = data
	s.starts = append(s.starts, start)
	s.ready = append(s.ready, ReadySegment{id, start, end - start, true})
	if evicted {
		s.timeline.WindowStart = s.ready[0].Start
		s.timeline.SegmentStart = max(s.timeline.WindowStart, s.timeline.SegmentStart)
	}
	s.timeline.WindowEnd = max(s.timeline.WindowEnd, end)
	if !s.published.Load() {
		s.timeline.SegmentStart = start
		s.publish(s.playlist())
	}
	return nil
}

func (s *session) playlist() Playlist {
	return Playlist{"hls_playlist", s.id, s.timeline, slices.Clone(s.ready)}
}

// Playlist returns a snapshot for an event update, without predicting
// any future segment IDs. V1 has no inbound playlist polling payload.
func (p *Peer) Playlist(playbackID, sessionID string) (Playlist, error) {
	s := p.lookup(playbackID, sessionID)
	if s == nil {
		return Playlist{}, ErrClosed
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if len(s.ready) == 0 {
		return Playlist{}, ErrClosed
	}
	if err := s.check(s.ctx); err != nil {
		return Playlist{}, err
	}
	return s.playlist(), nil
}

var ErrNotReady = errors.New("segment not in the ready playlist")

func (s *session) get(ctx context.Context, id string) (HLSSegment, error) {
	s.mu.Lock()
	data, ok := s.data[id]
	if !ok {
		s.mu.Unlock()
		return HLSSegment{}, ErrNotReady
	}
	s.reading[id]++
	// Seek replaces the consumption map. A GET spanning the seek keeps
	// the bytes pinned, but only marks the original map on completion.
	consumed := s.consumed
	s.mu.Unlock()
	out := HLSSegment{"hls_segment", s.id, id, crypto.Encode(data)}
	err := s.check(ctx)
	s.mu.Lock()
	if err == nil {
		consumed[id] = true
	}
	s.reading[id]--
	if s.reading[id] == 0 {
		delete(s.reading, id)
		s.wakeProducerLocked()
	}
	s.mu.Unlock()
	if err != nil {
		return HLSSegment{}, err
	}
	return out, context.Cause(s.ctx)
}
