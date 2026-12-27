package media

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"testing"
	"time"
)

func TestHLSSlidingWindow(t *testing.T) {
	testWindow(t, shortMovie("mp4", false, 7, 7), 240<<10, 7, true)
}

// Optional reproduction of the original large fixture. The default suite
// also exercises backpressure with the smaller real encode above.
func TestHLSHighBitrate(t *testing.T) {
	if os.Getenv("PANE_HLS_STRESS") != "1" {
		t.Skip("set PANE_HLS_STRESS=1 for the 42 s 32 Mbit/s run")
	}
	testWindow(t, func(t *testing.T, root string) string {
		tool(t, "ffmpeg", "-f", "lavfi", "-i", "testsrc2=size=320x180:rate=25:duration=42",
			"-f", "lavfi", "-i", "sine=frequency=440:sample_rate=48000:duration=42",
			"-c:v", "libx264", "-preset", "ultrafast", "-g", "25", "-sc_threshold", "0",
			"-b:v", "32M", "-maxrate", "32M", "-minrate", "32M", "-bufsize", "4M",
			"-x264-params", "nal-hrd=cbr:force-cfr=1", "-c:a", "pcm_s16le", filepath.Join(root, "high.mkv"))
		return "high.mkv"
	}, 128<<20, 42, false)
}

func testWindow(t *testing.T, makeFile func(*testing.T, string) string, budget, parts int, stall bool) {
	b := newBench(t, makeFile, Config{DisableHardware: true, HLSWindowBytes: budget})
	req := request(b.src, 0)
	req.Delivery, req.Mode, req.Quality = HLS(), "audio_only", "original"
	first := call[Playlist](t, b.Peer, req)
	s := b.lookup("player", first.SessionID)
	if s == nil || s.encoder != "copy" {
		t.Fatal("expected a live stream copy")
	}
	// Make the producer encounter a slow player before consuming anything.
	if stall {
		waitUntil(t, func() bool {
			s.mu.Lock()
			defer s.mu.Unlock()
			return s.blocked != nil
		})
	}
	total, count := 0, 0
	seen := map[string]bool{}
	deadline := time.Now().Add(time.Duration(2*parts) * time.Second)
	for {
		if time.Now().After(deadline) {
			t.Fatal("blocked at live limit")
		}
		s.mu.Lock()
		bytes := 0
		for _, data := range s.data {
			bytes += len(data)
		}
		if bytes != s.liveBytes || bytes > budget {
			s.mu.Unlock()
			t.Fatalf("live bytes over budget: %d", bytes)
		}
		eos := s.eos
		s.mu.Unlock()
		list, err := b.Playlist("player", s.id)
		must(t, err)
		if list.Timeline.WindowStart != list.Segments[0].Start {
			t.Fatal(list.Timeline)
		}
		for _, part := range list.Segments {
			if seen[part.SegmentID] {
				continue
			}
			if !part.Ready || part.SegmentID != fmt.Sprintf("s%d", count) {
				t.Fatalf("segment gap or reuse: %v", part)
			}
			got := call[HLSSegment](t, b.Peer, HLSGet{"hls_get", s.id, part.SegmentID})
			total += len(decode(t, got.Data))
			seen[part.SegmentID] = true
			count++
		}
		if eos {
			if count != parts || total <= budget || list.Timeline.WindowStart <= 0 || list.Timeline.WindowEnd != list.Timeline.Duration {
				t.Fatal(count, total, list.Timeline)
			}
			_, err = b.Handle(t.Context(), "player", message(t, "expired", HLSGet{"hls_get", s.id, "s0"}))
			if err != ErrNotReady {
				t.Fatalf("evicted segment: %v", err)
			}
			t.Logf("%d unique segments, %d cumulative bytes, %d live budget, final window %d..%d ms", count, total, budget, list.Timeline.WindowStart, list.Timeline.WindowEnd)
			break
		}
		time.Sleep(10 * time.Millisecond)
	}
}

func TestInvalidFollowupDuringDebounce(t *testing.T) {
	b := newBench(t, fixture, Config{DisableHardware: true})
	call[FMP4Segment](t, b.Peer, request(b.src, 0))
	valid := message(t, "valid", request(b.src, 12000))
	invalid := message(t, "invalid", request(b.src, 30001))
	result := make(chan error, 1)
	go func() {
		out, err := b.Handle(t.Context(), "player", valid)
		if err == nil && out.(FMP4Segment).Timeline.Position != 12000 {
			err = ErrTarget
		}
		result <- err
	}()
	waitUntil(t, func() bool {
		b.mu.Lock()
		defer b.mu.Unlock()
		s := b.sessions["player"]
		return s != nil && s.requestID == "valid" && !s.published.Load()
	})
	if _, err := b.Handle(t.Context(), "player", invalid); err != ErrTarget {
		t.Fatal(err)
	}
	must(t, <-result)
	if _, err := b.Handle(t.Context(), "player", invalid); err != ErrTarget {
		t.Fatal(err)
	}
	b.mu.Lock()
	s := b.sessions["player"]
	b.mu.Unlock()
	if s == nil || s.requestID != "valid" {
		t.Fatal("lost valid seek")
	}
	call[FMP4Segment](t, b.Peer, FMP4Get{"fmp4_get", s.id, 1})
	t.Log("30001 ms rejected during debounce and after publication, 12000 ms session remained playable")
}

func TestCancelWaitingForPin(t *testing.T) {
	b := newBench(t, small, Config{})
	// Model an in-progress authorization, withholding its completion
	// until the waiter has actually returned.
	opening := &source{ready: make(chan struct{}), users: 1}
	b.pinsMu.Lock()
	b.pins[b.src.FileID] = opening
	b.pinsMu.Unlock()
	pending := message(t, "pending", TailRead{"tail_read", b.src, 2})
	done := make(chan error, 1)
	go func() {
		_, err := b.Handle(t.Context(), "player", pending)
		done <- err
	}()
	waitUntil(t, func() bool {
		b.pinsMu.Lock()
		defer b.pinsMu.Unlock()
		return opening.users == 2
	})
	b.Cancel("pending")
	select {
	case err := <-done:
		if !errors.Is(err, context.Canceled) {
			t.Fatal(err)
		}
	case <-time.After(500 * time.Millisecond):
		t.Fatal("waiter did not cancel")
	}
	b.pinsMu.Lock()
	users := opening.users
	delete(b.pins, b.src.FileID)
	b.pinsMu.Unlock()
	if users != 1 {
		t.Fatal("other consumer lost its pin")
	}
	call[OriginalBytes](t, b.Peer, TailRead{"tail_read", b.src, 2})
}

func TestStopReleasesLastPin(t *testing.T) {
	b := newBench(t, shortMovie("mp4", false, 4, 4), Config{MaxConcurrent: 2, DisableHardware: true})
	path := filepath.Join(b.root, "short.mp4")
	req := request(b.src, 0)
	call[FMP4Segment](t, b.Peer, req)
	_, err := b.Handle(t.Context(), "other", message(t, "second", req))
	must(t, err)
	b.Stop("other")
	if f, err := os.OpenFile(path, os.O_WRONLY, 0); err == nil {
		f.Close()
		t.Fatal("first stop released a still-active pin")
	}
	call[FMP4Segment](t, b.Peer, request(b.src, 1500))
	call[OriginalBytes](t, b.Peer, TailRead{"tail_read", b.src, 2})
	b.Stop("player")
	f, err := os.OpenFile(path, os.O_WRONLY, 0)
	must(t, err)
	must(t, f.Close())
	select {
	case <-b.Aborts():
		t.Fatal("explicit stop signalled a version change")
	case <-time.After(25 * time.Millisecond):
	}
}

func TestStopDuringProbe(t *testing.T) {
	b := newBench(t, shortMovie("mp4", false, 4, 4), Config{DisableHardware: true})
	observe := b.engine.observeProcess
	started := make(chan struct{}, 2)
	b.engine.observeProcess = func(tool string, pid uint32) {
		observe(tool, pid)
		if tool == "ffprobe" {
			started <- struct{}{}
		}
	}
	request := message(t, "start", request(b.src, 0))
	done := make(chan error, 1)
	go func() {
		_, err := b.Handle(t.Context(), "player", request)
		done <- err
	}()
	select {
	case <-started:
	case <-time.After(3 * time.Second):
		t.Fatal("probe did not start")
	}
	b.Stop("player")
	if err := <-done; err != ErrClosed && !errors.Is(err, context.Canceled) {
		t.Fatal(err)
	}
	b.audit.check(t)
	f, err := os.OpenFile(filepath.Join(b.root, "short.mp4"), os.O_WRONLY, 0)
	must(t, err)
	must(t, f.Close())
}
