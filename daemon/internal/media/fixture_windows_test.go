package media

import (
	"bytes"
	"context"
	"crypto/rand"
	"encoding/json/v2"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"sync"
	"testing"
	"time"

	"golang.org/x/sys/windows"
	"pane/daemon/internal/crypto"
	"pane/daemon/internal/files"
	"pane/daemon/internal/scheduler"
)

func must(t *testing.T, err error) {
	t.Helper()
	if err != nil {
		t.Fatal(err)
	}
}

// Test harness only. Paths are to isolated generated fixtures and captures,
// never supplied by a peer or used to exercise the production input bridge.
func tool(t *testing.T, program string, args ...string) []byte {
	t.Helper()
	ctx, cancel := context.WithTimeout(t.Context(), 30*time.Second)
	defer cancel()
	cmd := exec.CommandContext(ctx, program, append([]string{"-hide_banner", "-v", "error"}, args...)...)
	var diagnostic bytes.Buffer
	cmd.Stderr = &diagnostic
	data, err := cmd.Output()
	if err != nil {
		t.Fatalf("%s: %v %s", program, err, diagnostic.String())
	}
	return data
}

func fixture(t *testing.T, root string) string {
	t.Helper()
	sub := filepath.Join(root, "cue.srt")
	must(t, os.WriteFile(sub, []byte("1\n00:00:27,000 --> 00:00:28,500\nNear the end\n"), 0600))
	tool(t, "ffmpeg", "-nostdin", "-f", "lavfi", "-i", "testsrc2=size=320x180:rate=30:duration=30",
		"-f", "lavfi", "-i", "sine=frequency=400:sample_rate=48000:duration=30",
		"-f", "lavfi", "-i", "sine=frequency=880:sample_rate=48000:duration=30", "-i", sub,
		"-map", "0:v", "-map", "1:a", "-map", "2:a", "-map", "3:s", "-c:v", "libx264", "-preset", "ultrafast",
		"-vf", "select='not(between(t,6,8)*mod(n,2))'", "-fps_mode:v", "vfr", "-g", "135", "-sc_threshold", "0",
		"-force_key_frames", "expr:gte(t,n_forced*4.5)", "-c:a", "pcm_s16le", "-ac:a:1", "2", "-c:s", "subrip",
		"-output_ts_offset", "30", filepath.Join(root, "movie.mkv"))
	return "movie.mkv"
}

func hd(t *testing.T, root string) string {
	tool(t, "ffmpeg", "-nostdin", "-f", "lavfi", "-i", "color=c=blue:size=1920x1080:rate=24:duration=10",
		"-f", "lavfi", "-i", "sine=frequency=880:sample_rate=48000:duration=10",
		"-c:v", "libx264", "-preset", "ultrafast", "-g", "120", "-c:a", "aac", "-output_ts_offset", "30", filepath.Join(root, "hd.mp4"))
	return "hd.mp4"
}

type audit struct {
	mu    sync.Mutex
	pids  []uint32
	addrs []string
	root  string
}

func (a *audit) watch(e *Engine) {
	e.observeProcess = func(_ string, pid uint32) {
		a.mu.Lock()
		defer a.mu.Unlock()
		a.pids = append(a.pids, pid)
	}
	e.observeListener = func(addr string) {
		a.mu.Lock()
		defer a.mu.Unlock()
		a.addrs = append(a.addrs, addr)
	}
}

func (a *audit) check(t *testing.T) {
	t.Helper()
	a.mu.Lock()
	defer a.mu.Unlock()
	for _, pid := range a.pids {
		h, err := windows.OpenProcess(windows.SYNCHRONIZE, false, pid)
		if err == windows.ERROR_INVALID_PARAMETER {
			continue
		}
		must(t, err)
		status, err := windows.WaitForSingleObject(h, 0)
		windows.CloseHandle(h)
		if err != nil || status != windows.WAIT_OBJECT_0 {
			t.Fatalf("unreaped pid %d", pid)
		}
	}
	for _, addr := range a.addrs {
		ln, err := net.Listen("tcp4", addr)
		if err != nil {
			t.Fatalf("feeder still bound: %v", err)
		}
		ln.Close()
	}
	entries, err := os.ReadDir(a.root)
	must(t, err)
	if len(entries) != 0 {
		t.Fatalf("%d orphan session entries", len(entries))
	}
	if len(a.pids) > 0 {
		t.Logf("cleanup: %d child PIDs, %d listeners checked, 0 live, 0 spool entries", len(a.pids), len(a.addrs))
	}
	a.pids, a.addrs = nil, nil
}

type bench struct {
	*Peer
	src        Source
	root       string
	audit      *audit
	disconnect context.CancelFunc
}

func newBench(t *testing.T, makeFile func(*testing.T, string) string, config Config) *bench {
	t.Helper()
	root := t.TempDir()
	name := makeFile(t, root)
	r := files.NewRegistry()
	must(t, r.Add("share", root, files.Permissions{Preview: true, Stat: true}))
	t.Cleanup(func() { must(t, r.Close()) })
	entry, err := r.Stat("phone", files.Path("share", name))
	must(t, err)
	config.TempRoot = t.TempDir()
	e := New(r, config)
	a := &audit{root: config.TempRoot}
	a.watch(e)
	ctx, cancel := context.WithCancel(t.Context())
	p := e.Connect(ctx, "phone", Client{H264: true, MaxBitrate: 50_000_000})
	t.Cleanup(func() { cancel(); p.Close(); a.check(t) })
	return &bench{p, Source{entry.FileID, entry.Version}, root, a, cancel}
}

func message(t *testing.T, id string, v any) scheduler.Message {
	t.Helper()
	lane := scheduler.Playback
	if _, cancel := v.(Cancel); cancel {
		lane = scheduler.Control
	}
	payload, err := json.Marshal(v)
	must(t, err)
	return scheduler.Message{Version: 1, MessageID: rand.Text(), RequestID: id, Lane: lane, Payload: payload}
}

func call[T any](t *testing.T, p *Peer, v any) T {
	t.Helper()
	id := rand.Text()
	got, err := p.Handle(t.Context(), "player", message(t, id, v))
	must(t, err)
	_, err = scheduler.Encode(message(t, id, got))
	must(t, err)
	out, ok := got.(T)
	if !ok {
		t.Fatalf("unexpected response %T", got)
	}
	return out
}

func decode(t *testing.T, data string) []byte {
	t.Helper()
	b, err := crypto.Decode(data)
	must(t, err)
	return b
}

func request(src Source, target int64) StartPlayback {
	return StartPlayback{"start_playback", src, target, "transcode", "1080p", "default", "none", FMP4()}
}
