package media

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"pane/daemon/internal/files"
)

func checkWriter(t *testing.T, b *bench, writable bool) {
	t.Helper()
	f, err := os.OpenFile(filepath.Join(b.root, "short.mp4"), os.O_WRONLY, 0)
	if err == nil {
		must(t, f.Close())
	}
	if (err == nil) != writable {
		t.Fatalf("expected writable=%t, open returned %v", writable, err)
	}
}

func cancelStart(t *testing.T, b *bench, id string) {
	t.Helper()
	out, err := b.Handle(t.Context(), "player", message(t, "abandon", Cancel{"cancel", id}))
	must(t, err)
	if out != nil {
		t.Fatal("cancel returned a payload")
	}
}

func waitSessionEnd(t *testing.T, s *session) {
	t.Helper()
	select {
	case <-s.done:
	case <-time.After(3 * time.Second):
		t.Fatal("session failed to drain")
	}
}

func TestSupersededProbeCannotRevive(t *testing.T) {
	b := newBench(t, shortMovie("mp4", false, 4, 4), Config{DisableHardware: true})
	entered, release := make(chan struct{}), make(chan struct{})
	unblock := sync.OnceFunc(func() { close(release) })
	defer unblock()
	observe := b.engine.observeProcess
	var held atomic.Bool
	b.engine.observeProcess = func(name string, pid uint32) {
		observe(name, pid)
		if name == "ffprobe" && held.CompareAndSwap(false, true) {
			close(entered)
			<-release
		}
	}
	first := message(t, "first", request(b.src, 0))
	stale := make(chan error, 1)
	go func() {
		out, err := b.Handle(t.Context(), "player", first)
		if out != nil {
			err = errors.New("obsolete start returned a payload")
		}
		stale <- err
	}()
	select {
	case <-entered:
	case <-time.After(3 * time.Second):
		t.Fatal("first probe not reached")
	}
	out, err := b.Handle(t.Context(), "player", message(t, "second", request(b.src, 2500)))
	must(t, err)
	init := out.(FMP4Segment)
	s := b.lookup("player", init.SessionID)
	if s == nil || init.Timeline.Position != 2500 {
		t.Fatal("successor missing")
	}
	cancelStart(t, b, "second")
	waitSessionEnd(t, s)
	unblock()
	select {
	case err = <-stale:
		if !errors.Is(err, ErrClosed) && !errors.Is(err, context.Canceled) {
			t.Fatalf("obsolete start returned %v", err)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("obsolete probe still running")
	}
	b.mu.Lock()
	active, pending := len(b.sessions), len(b.preparing)
	b.mu.Unlock()
	if active != 0 || pending != 0 {
		t.Fatalf("revived %d sessions, %d pending", active, pending)
	}
	_, err = b.Handle(t.Context(), "player", message(t, "stale", FMP4Get{"fmp4_get", init.SessionID, 1}))
	if !errors.Is(err, ErrClosed) {
		t.Fatal(err)
	}
	checkWriter(t, b, true)
	t.Log("held 0 ms probe behind 2500 ms start and cancellation, no session revived")
}

func TestSharedDeviceGrant(t *testing.T) {
	b := newBench(t, shortMovie("mp4", false, 5, 5), Config{MaxConcurrent: 2, DisableHardware: true})
	other := b.engine.Connect(t.Context(), b.device, b.client)
	defer other.Close()
	req := request(b.src, 0)
	call[FMP4Segment](t, b.Peer, req)
	second := call[FMP4Segment](t, other, req)
	checkWriter(t, b, false)
	b.Stop("player")
	checkWriter(t, b, false)
	call[FMP4Segment](t, other, FMP4Get{"fmp4_get", second.SessionID, 1})
	b.Close()
	tail := call[OriginalBytes](t, other, TailRead{"tail_read", b.src, 5})
	if tail.Offset != b.src.Version.Size-5 || len(decode(t, tail.Data)) != 5 {
		t.Fatal("tail read failed")
	}
	call[FMP4Segment](t, other, FMP4Get{"fmp4_get", second.SessionID, 2})
	checkWriter(t, b, false)
	other.Stop("player")
	checkWriter(t, b, true)
	select {
	case a := <-other.Aborts():
		t.Fatalf("false revocation: %+v", a)
	default:
	}
	t.Log("second peer retained playback and tail reads after first stop and disconnect, last stop released writer exclusion")
}

func TestSharedGrantRevocation(t *testing.T) {
	b := newBench(t, small, Config{})
	other := b.engine.Connect(t.Context(), b.device, b.client)
	defer other.Close()
	req := TailRead{"tail_read", b.src, 2}
	call[OriginalBytes](t, b.Peer, req)
	call[OriginalBytes](t, other, req)
	must(t, b.engine.registry.Remove("share"))
	for _, p := range []*Peer{b.Peer, other} {
		select {
		case got := <-p.Aborts():
			if got != abort(b.src.FileID) {
				t.Fatal(got)
			}
		case <-time.After(3 * time.Second):
			t.Fatal("missing shared grant revocation")
		}
		call[Abort](t, p, req)
	}
}

func TestTerminalGrantRelease(t *testing.T) {
	t.Run("wire-cancel-during-probe", func(t *testing.T) {
		b := newBench(t, shortMovie("mp4", false, 4, 4), Config{DisableHardware: true})
		observe := b.engine.observeProcess
		b.engine.observeProcess = func(name string, pid uint32) {
			observe(name, pid)
			if name == "ffprobe" {
				cancelStart(t, b, "start")
			}
		}
		_, err := b.Handle(t.Context(), "player", message(t, "start", request(b.src, 0)))
		if !errors.Is(err, context.Canceled) {
			t.Fatalf("cancel during probe returned %v", err)
		}
		checkWriter(t, b, true)
	})
	for _, action := range []string{"wire-cancel", "idle-timeout"} {
		t.Run(action, func(t *testing.T) {
			b := newBench(t, shortMovie("mp4", false, 4, 4), Config{DisableHardware: true})
			out, err := b.Handle(t.Context(), "player", message(t, "start", request(b.src, 0)))
			must(t, err)
			s := b.lookup("player", out.(FMP4Segment).SessionID)
			if s == nil {
				t.Fatal("missing player")
			}
			checkWriter(t, b, false)
			if action == "wire-cancel" {
				cancelStart(t, b, "start")
			} else {
				s.idle.Reset(20 * time.Millisecond)
			}
			waitSessionEnd(t, s)
			checkWriter(t, b, true)
			b.Stop("player")
			select {
			case a := <-b.Aborts():
				t.Fatalf("false revocation: %+v", a)
			default:
			}
		})
	}
}

func TestTimeoutDuringProbeReleasesPin(t *testing.T) {
	b := newBench(t, shortMovie("mp4", false, 4, 4), Config{DisableHardware: true, IdleTimeout: 50 * time.Millisecond})
	observe := b.engine.observeProcess
	probed := false
	b.engine.observeProcess = func(name string, pid uint32) {
		observe(name, pid)
		if name == "ffprobe" {
			probed = true
			// Keep the probe pending past its own deadline even on a fast host.
			time.Sleep(2 * b.engine.config.IdleTimeout)
		}
	}
	_, err := b.Handle(t.Context(), "player", message(t, "start", request(b.src, 0)))
	if !probed || !errors.Is(err, context.DeadlineExceeded) || b.ctx.Err() != nil {
		t.Fatalf("probe started=%t, error=%v, peer error=%v", probed, err, b.ctx.Err())
	}
	checkWriter(t, b, true)
	t.Log("50 ms probe deadline released writer exclusion while peer remained connected")
}

func TestReplacedStartDrainsSharedGrant(t *testing.T) {
	b := newBench(t, shortMovie("mp4", false, 4, 4), Config{DisableHardware: true})
	_, finishStart, err := b.HandleForDelivery(t.Context(), "player", message(t, "first", request(b.src, 0)))
	must(t, err)
	if finishStart == nil {
		t.Fatal("missing start cleanup")
	}
	// Hold the same reference as an in-flight range across the file switch.
	src, err := b.pin(t.Context(), b.src)
	must(t, err)
	release := sync.OnceFunc(func() { b.unpin(src, false) })
	defer release()

	name := shortMovie("mkv", false, 5, 5)(t, b.root)
	entry, err := b.engine.registry.Stat(b.device, files.Path("share", name))
	must(t, err)
	next := call[FMP4Segment](t, b.Peer, request(Source{entry.FileID, entry.Version}, 0))
	finishStart(false)
	must(t, src.check(t.Context()))
	checkWriter(t, b, false)
	release()
	checkWriter(t, b, true)
	call[FMP4Segment](t, b.Peer, FMP4Get{"fmp4_get", next.SessionID, 1})
	must(t, b.StopSession("player", next.SessionID))
	b.audit.check(t)
}
