package media

import (
	"context"
	"errors"
	"os"
	"strconv"
	"testing"
	"time"

	"pane/daemon/internal/files"
)

func waitUntil(t *testing.T, ready func() bool) {
	t.Helper()
	deadline := time.Now().Add(4 * time.Second)
	for !ready() {
		if time.Now().After(deadline) {
			t.Fatal("deadline waiting for state")
		}
		time.Sleep(time.Millisecond)
	}
}

func TestRapidSeek(t *testing.T) {
	b := newBench(t, hd, Config{DisableHardware: true})
	info, err := b.Inspect(t.Context(), b.src)
	must(t, err)
	closeMS(t, info.StartMs, 30000, 30)
	closeMS(t, info.DurationMs, 10000, 50)
	req := request(b.src, 0)
	first := call[FMP4Segment](t, b.Peer, req)
	checkFirst := func(init FMP4Segment, height int) {
		part := call[FMP4Segment](t, b.Peer, FMP4Get{"fmp4_get", init.SessionID, 1})
		result := measure(t, append(decode(t, init.Data), decode(t, part.Data)...), "mp4")
		if result.Streams[0].Height != height {
			t.Fatalf("height=%d", result.Streams[0].Height)
		}
		firstPTS, _ := millis(result.Streams[0].StartTime)
		closeMS(t, part.Timeline.SegmentStart, init.Timeline.Position+firstPTS, 1)
	}
	checkFirst(first, 1080)
	other := b.engine.Connect(t.Context(), "phone", Client{})
	defer other.Close()
	if _, err := other.Handle(t.Context(), "different", message(t, "busy", req)); !errors.Is(err, ErrBusy) {
		t.Fatalf("global limit: %v", err)
	}
	if _, err := other.Handle(t.Context(), "player", message(t, "cross", FMP4Get{"fmp4_get", first.SessionID, 2})); err != ErrClosed {
		t.Fatal("session crossed peer boundary")
	}

	type result struct {
		response any
		err      error
	}
	replies := make(chan result, 3)
	var oldIDs []string
	before := len(b.audit.pids)
	for n, target := range []int64{2000, 4100, 6745} {
		req.Target = target
		m := message(t, "seek"+strconv.Itoa(n), req)
		go func() {
			out, err := b.Handle(t.Context(), "player", m)
			replies <- result{out, err}
		}()
		waitUntil(t, func() bool {
			b.mu.Lock()
			defer b.mu.Unlock()
			s := b.sessions["player"]
			if s == nil || s.requestID != m.RequestID {
				return false
			}
			if n < 2 {
				oldIDs = append(oldIDs, s.id)
			}
			return true
		})
	}
	var final FMP4Segment
	stale := 0
	for range 3 {
		r := <-replies
		if errors.Is(r.err, ErrClosed) {
			stale++
			continue
		}
		must(t, r.err)
		final = r.response.(FMP4Segment)
	}
	// Two probes and a single encode. No intermediate target spawned a job.
	if stale != 2 || len(b.audit.pids)-before != 3 || final.Timeline.Position != 6745 {
		t.Fatalf("stale=%d new jobs=%d final=%+v", stale, len(b.audit.pids)-before, final.Timeline)
	}
	checkFirst(final, 1080)
	pos, err := b.Seek(t.Context(), "player", final.SessionID, "inWindow", 6950)
	must(t, err)
	req.Target = pos.(Position).Timeline.Position
	req.Quality = "720p"
	changed := call[FMP4Segment](t, b.Peer, req)
	if changed.Timeline.Position != 6950 || changed.Timeline.Duration != first.Timeline.Duration {
		t.Fatal(changed.Timeline)
	}
	checkFirst(changed, 720)
	for _, id := range append(oldIDs, first.SessionID, final.SessionID) {
		_, err = b.Handle(t.Context(), "player", message(t, "stale", FMP4Get{"fmp4_get", id, 2}))
		if err != ErrClosed {
			t.Fatalf("stale pull: %v", err)
		}
	}
	b.Stop("player")
	if len(b.engine.slots) != 0 {
		t.Fatal("slot leak")
	}
	t.Logf("MP4 start=%d duration=%d, 3 seeks -> 6745, 1080p -> 720p at 6950, 4 stale IDs rejected, peer limit=1", info.StartMs, info.DurationMs)
}

func TestCleanup(t *testing.T) {
	for _, reason := range []string{"stop", "cancel", "timeout", "disconnect", "share", "version"} {
		t.Run(reason, func(t *testing.T) {
			b := newBench(t, fixture, Config{DisableHardware: true})
			req := request(b.src, 0)
			req.Delivery = HLS()
			out, err := b.Handle(t.Context(), "player", message(t, "start", req))
			must(t, err)
			list := out.(Playlist)
			s := b.lookup("player", list.SessionID)
			entries, err := os.ReadDir(b.audit.root)
			must(t, err)
			if s == nil || len(entries) != 1 || len(b.engine.slots) != 1 {
				t.Fatal("expected active HLS job")
			}
			switch reason {
			case "stop":
				b.Stop("player")
			case "cancel":
				_, err = b.Handle(t.Context(), "player", message(t, "control", Cancel{"cancel", "start"}))
				must(t, err)
			case "timeout":
				s.idle.Reset(20 * time.Millisecond)
			case "disconnect":
				b.disconnect()
			case "share":
				must(t, b.engine.registry.Remove("share"))
				waitAbort(t, b)
			case "version":
				bad := b.src
				bad.Version.MtimeUnixNano++
				call[Abort](t, b.Peer, TailRead{"tail_read", bad, 10})
				waitAbort(t, b)
			}
			select {
			case <-s.done:
			case <-time.After(3 * time.Second):
				t.Fatal("session did not exit")
			}
			if reason == "timeout" && context.Cause(s.ctx) != context.DeadlineExceeded {
				t.Fatal(context.Cause(s.ctx))
			}
			if reason == "share" && !errors.Is(context.Cause(s.ctx), files.VersionMismatch) {
				t.Fatal(context.Cause(s.ctx))
			}
			if len(b.engine.slots) != 0 {
				t.Fatal("slot leak")
			}
			_, err = b.Handle(t.Context(), "player", message(t, "stale", HLSGet{"hls_get", list.SessionID, "s0"}))
			if !errors.Is(err, ErrClosed) && !errors.Is(err, context.Canceled) {
				t.Fatal("old bytes returned")
			}
			b.audit.check(t)
		})
	}
}

func TestCancelProbe(t *testing.T) {
	b := newBench(t, fixture, Config{})
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	observe := b.engine.observeProcess
	b.engine.observeProcess = func(tool string, pid uint32) {
		observe(tool, pid)
		if tool == "ffprobe" {
			cancel()
		}
	}
	if _, err := b.Inspect(ctx, b.src); !errors.Is(err, context.Canceled) {
		t.Fatal(err)
	}
	if len(b.audit.pids) != 1 || len(b.audit.addrs) != 1 {
		t.Fatal("probe did not run")
	}
	b.audit.check(t)
}
