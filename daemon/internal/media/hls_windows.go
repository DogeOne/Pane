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
)

// Use the segment muxer's completion records and standalone MPEG-TS objects.
// It writes the first CSV start as zero even on fractional seeks, so read
// the actual first video PES PTS. The muxer adds one second to both tracks
// to keep AAC priming positive without independently shifting each segment.
func transportStart(data []byte) (int64, error) {
	if len(data)%188 != 0 {
		return 0, ErrMedia
	}
	for len(data) >= 188 {
		packet := data[:188]
		data = data[188:]
		if packet[0] != 0x47 {
			return 0, ErrMedia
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
		if be.Uint32(pes)&0xfffffff0 != 0x000001e0 || pes[7]&0x80 == 0 {
			continue
		}
		b := pes[9:]
		pts := int64(b[0]&14)<<29 | int64(b[1])<<22 | int64(b[2]&254)<<14 | int64(b[3])<<7 | int64(b[4])>>1
		return (pts+45)/90 - 1000, nil
	}
	return 0, ErrMedia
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
	// The child only sees the service's private output pattern. Limit
	// generation ahead of playback and bound all retained ready bytes.
	before = append(before, "-readrate", "1.5", "-readrate_initial_burst", "4")
	after = append(after, "-f", "segment", "-segment_time", "1", "-segment_format", "mpegts",
		"-segment_format_options", "mpegts_copyts=1:avoid_negative_ts=disabled:pes_payload_size=0",
		"-initial_offset", "1", "-avoid_negative_ts", "disabled", "-segment_list", "pipe:1", "-segment_list_type", "csv",
		filepath.Join(dir, "part%d.ts"))
	s.data = make(map[string][]byte)
	return e.input(s.ctx, s.src, "ffmpeg", before, after, func(r io.Reader) error {
		scanner := bufio.NewScanner(r)
		total := 0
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
			total += len(data)
			if total > 128<<20 || n >= 4096 {
				return ErrLimit
			}
			start, err := transportStart(data)
			if err != nil || start < 0 || n == 0 && s.encoder == "copy" && start != 0 {
				return ErrMedia
			}
			if err = s.appendHLS(data, start, end); err != nil {
				return err
			}
		}
		if scanner.Err() != nil || total == 0 {
			return ErrMedia
		}
		return nil
	})
}

func (s *session) appendHLS(data []byte, start, end int64) error {
	if err := s.src.check(s.ctx); err != nil {
		return err
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	start += s.req.Target
	end = min(s.timeline.Duration, s.req.Target+end)
	if end <= start {
		return ErrMedia
	}
	if n := len(s.ready); n > 0 {
		prev := &s.ready[n-1]
		if start <= prev.Start {
			return ErrMedia
		}
	}
	id := fmt.Sprintf("s%d", len(s.ready))
	s.data[id] = data
	s.starts = append(s.starts, start)
	s.ready = append(s.ready, ReadySegment{id, start, end - start, true})
	s.timeline.WindowEnd = end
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
	s.mu.Unlock()
	if !ok {
		return HLSSegment{}, ErrNotReady
	}
	out := HLSSegment{"hls_segment", s.id, id, crypto.Encode(data)}
	return out, s.check(ctx)
}
