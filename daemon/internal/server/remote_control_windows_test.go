package server

import (
	"context"
	"io"
	"net/http"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"pane/daemon/internal/admin"
	"pane/daemon/internal/crypto"
	rd "pane/daemon/internal/remotedesktop"
	"pane/daemon/internal/store"
)

// The paired tests replace every interactive Windows operation at startup.
type testDesktop struct {
	audio               testAudio
	mu                  sync.Mutex
	text                string
	noText              atomic.Bool
	reading, resume     chan struct{}
	events              []rd.Input
	unavailable, locked atomic.Bool
	running, starts     atomic.Int32
	swapped             atomic.Bool
}

func (f *testDesktop) Read() (string, error) {
	if f.reading != nil {
		close(f.reading)
		<-f.resume
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.noText.Load() {
		return "", rd.ErrClipboardEmpty
	}
	return f.text, nil
}
func (f *testDesktop) Write(text string, check func() error) error {
	if err := check(); err != nil {
		return err
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	f.text = text
	return nil
}
func (f *testDesktop) Send(ops []rd.Input) int {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.events = append(f.events, ops...)
	return len(ops)
}

func (f *testDesktop) released() bool {
	f.mu.Lock()
	defer f.mu.Unlock()
	n := len(f.events)
	return n >= 4 && f.events[n-2].VK == 17 && f.events[n-2].Flags == 2 && f.events[n-1].Flags == 4
}

func (f *testDesktop) Available() bool { return !f.unavailable.Load() }
func (f *testDesktop) Capture(ctx context.Context, _ rd.CaptureSpec, emit func(string, rd.Frame) error) error {
	f.starts.Add(1)
	if f.running.Add(1) != 1 {
		panic("overlapping captures")
	}
	defer f.running.Add(-1)
	if err := emit("libx264", rd.Frame{Payload: []byte{0, 0, 0, 1, 7, 1, 0, 0, 0, 1, 8, 1, 0, 0, 0, 1, 5, 128}, Flags: rd.FlagKeyframe}); err != nil {
		return err
	}
	<-ctx.Done()
	return ctx.Err()
}

func remoteHost(t *testing.T) (*Server, *admin.Client, *testDesktop) {
	t.Helper()
	dir := t.TempDir()
	f := &testDesktop{}
	desktop := &rd.Desktop{
		Monitors: func() []rd.Monitor {
			name := "Test"
			if f.swapped.Load() {
				name = "Other"
			}
			return []rd.Monitor{{Name: name, Index: 0, Width: 1920, Height: 1080, Primary: true}}
		},
		Operable: func() bool { return !f.locked.Load() }, Screen: f, Audio: &f.audio, Input: f, Clipboard: f,
	}
	s, err := Start(Config{DataDir: dir, MTLSAddr: "127.0.0.1:0", PairAddr: "127.0.0.1:0", AdminAddr: "127.0.0.1:0", DisableMDNS: true, desktop: desktop})
	must(t, err)
	t.Cleanup(func() { must(t, s.Close()) })
	a, err := admin.Dial(dir)
	must(t, err)
	t.Cleanup(a.Close)
	return s, a, f
}

func remotePhone(t *testing.T, s *Server, a *admin.Client, id string) *phoneClient {
	t.Helper()
	key, err := crypto.NewIdentity()
	must(t, err)
	pin, _ := pairPhone(t, s, a, id, key, "")
	return connect(t, s.businessListener, key, pin)
}

var remoteRequest = rd.Request{MonitorIndex: 0, MaxWidth: 1280, FPS: 30, BitrateKbps: 4000}
var enabled = store.RemoteControlSettings{Enabled: true, AllowInput: true, AllowClipboard: true}

func remoteStart(t *testing.T, p *phoneClient) string {
	t.Helper()
	var info rd.SessionInfo
	p.raw("POST", "remote-desktop/session", remoteRequest, &info, 200)
	if !crypto.ValidNonce(info.SessionID) || info.SourceWidth != 1920 || info.SourceHeight != 1080 || info.StreamWidth != 1280 || info.StreamHeight != 720 || info.FPS != 30 || info.Encoder != "libx264" || !info.AllowInput || !info.AllowClipboard {
		t.Fatal(info)
	}
	return info.SessionID
}

func remoteStream(t *testing.T, p *phoneClient, id string) *http.Response {
	t.Helper()
	res, err := p.http.Get("https://" + p.addr + "/v1/remote-desktop/stream?sessionId=" + id)
	must(t, err)
	t.Cleanup(func() { res.Body.Close() })
	if res.StatusCode != 200 || res.ProtoMajor != 2 || res.Header.Get("Content-Type") != "application/octet-stream" || res.Header.Get("Cache-Control") != "no-store" ||
		res.Header.Get("X-Pane-Stream-Width") != "1280" || res.Header.Get("X-Pane-Stream-Height") != "720" || res.Header.Get("X-Pane-Encoder") != "libx264" {
		t.Fatal(res.Status, res.Header)
	}
	first, err := rd.ReadPacket(res.Body)
	if err != nil || first.Flags != rd.FlagKeyframe || len(first.Payload) != 18 || first.PTSUs == 0 {
		t.Fatal(first, err)
	}
	return res
}

func holdInputs(id string) map[string]any {
	return map[string]any{"sessionId": id, "events": []rd.Event{{Kind: "key", VK: 17, Action: "down"}, {Kind: "mouse_button", Button: "left", Action: "down", X: new(0.0), Y: new(1.0)}}}
}

func TestRemoteControlHTTP2(t *testing.T) {
	s, a, f := remoteHost(t)
	p, q := remotePhone(t, s, a, "first"), remotePhone(t, s, a, "second")
	var info rd.RemoteInfo
	p.raw("GET", "remote-desktop", nil, &info, 200)
	if !info.NativeSupported || !info.HoldLeaseSupported || info.NativeEnabled || !info.AllowInput || !info.AllowClipboard || !info.DesktopOperable || info.ActiveSession || len(info.Monitors) != 1 || !info.Monitors[0].Primary {
		t.Fatal(info)
	}
	fail := func(status int, want string) {
		t.Helper()
		var problem map[string]string
		p.raw("POST", "remote-desktop/session", remoteRequest, &problem, status)
		if problem["code"] != want {
			t.Fatal(problem)
		}
	}
	fail(403, "remote_control_disabled")
	must(t, a.Call(t.Context(), "remote-control/update", enabled, nil))
	f.locked.Store(true)
	fail(409, "desktop_unavailable")
	f.locked.Store(false)
	f.unavailable.Store(true)
	fail(503, "ffmpeg_unavailable")
	f.unavailable.Store(false)
	for _, bad := range []string{
		`{"monitorIndex":1,"maxWidth":1280,"fps":30,"bitrateKbps":4000}`,
		`{"monitorIndex":0,"maxWidth":1280,"fps":30,"bitrateKbps":4000,"extra":true}`,
		`{"maxWidth":1280,"fps":30,"bitrateKbps":4000}`,
	} {
		p.do("POST", "/v1/remote-desktop/session", []byte(bad), nil, 400)
	}
	id := remoteStart(t, p)
	stream := "remote-desktop/stream?sessionId=" + id
	clipboard := "remote-desktop/clipboard?sessionId=" + id
	checkClipboardError := func(peer *phoneClient, sessionID string, status int, code string) {
		t.Helper()
		var read, write map[string]string
		peer.raw("GET", "remote-desktop/clipboard?sessionId="+sessionID, nil, &read, status)
		peer.raw("POST", "remote-desktop/clipboard", map[string]string{"sessionId": sessionID, "text": "forbidden"}, &write, status)
		if read["code"] != code || write["code"] != code {
			t.Fatalf("clipboard: GET %v, POST %v, want %s", read, write, code)
		}
	}
	stop := map[string]string{"sessionId": id}
	q.raw("GET", stream, nil, nil, 404)
	checkClipboardError(q, id, 404, "session_not_found")
	checkClipboardError(p, "missing", 404, "session_not_found")
	q.raw("POST", "remote-desktop/input", holdInputs(id), nil, 404)
	q.raw("POST", "remote-desktop/stop", stop, nil, 404)
	p.raw("GET", "remote-desktop", nil, &info, 200)
	if !info.NativeEnabled || !info.ActiveSession || s.power.Active() != 1 {
		t.Fatal(info)
	}
	res := remoteStream(t, p, id)
	p.raw("GET", stream, nil, nil, 409)
	p.raw("GET", stream+"&sessionId=other", nil, nil, 400)
	p.raw("POST", "remote-desktop/stream", stop, nil, 405)
	heartbeat, err := rd.ReadPacket(res.Body)
	must(t, err)
	if heartbeat.Flags != 0 || len(heartbeat.Payload) != 0 || heartbeat.PTSUs < 1500000 {
		t.Fatal(heartbeat)
	}
	f.noText.Store(true)
	var empty map[string]string
	p.raw("GET", clipboard, nil, &empty, 409)
	if empty["code"] != "clipboard_no_text" || len(empty) != 1 {
		t.Fatal(empty)
	}
	f.noText.Store(false)
	for _, text := range []string{"读写中文 😀", strings.Repeat("a", 65536), strings.Repeat("\n", 65536), ""} {
		p.raw("POST", "remote-desktop/clipboard", map[string]string{"sessionId": id, "text": text}, nil, 204)
		var out map[string]string
		p.raw("GET", clipboard, nil, &out, 200)
		if out["text"] != text {
			t.Fatal("clipboard mismatch")
		}
	}
	for _, bad := range []string{strings.Repeat("x", 65537), "n\x00ul"} {
		p.raw("POST", "remote-desktop/clipboard", map[string]string{"sessionId": id, "text": bad}, nil, 400)
	}
	p.do("POST", "/v1/remote-desktop/input", []byte(`{"sessionId":"`+id+`","events":[{"kind":"key","action":"tap","vk":46,"modifiers":["ctrl","alt"]}]}`), nil, 400)
	p.raw("POST", "remote-desktop/input", holdInputs(id), nil, 204)
	must(t, a.Call(t.Context(), "remote-control/update", store.RemoteControlSettings{Enabled: true}, nil))
	if !f.released() {
		t.Fatal("held inputs survived live permission change")
	}
	var problem map[string]string
	p.raw("POST", "remote-desktop/input", holdInputs(id), &problem, 403)
	if problem["code"] != "remote_input_disabled" {
		t.Fatal(problem)
	}
	checkClipboardError(p, id, 403, "remote_clipboard_disabled")
	checkClipboardError(q, id, 404, "session_not_found")
	p.raw("POST", "remote-desktop/stop", stop, nil, 204)
	p.raw("POST", "remote-desktop/stop", stop, nil, 204)
	p.raw("GET", stream, nil, nil, 404)
	checkClipboardError(p, id, 404, "session_not_found")
	if s.RemoteControlActive() || s.power.Active() != 0 || f.running.Load() != 0 {
		t.Fatal("resources not released")
	}
	// Grants cannot be expanded beyond the starting session's permissions.
	var restricted rd.SessionInfo
	p.raw("POST", "remote-desktop/session", remoteRequest, &restricted, 200)
	must(t, a.Call(t.Context(), "remote-control/update", enabled, nil))
	p.raw("POST", "remote-desktop/input", holdInputs(restricted.SessionID), nil, 403)
	checkClipboardError(p, restricted.SessionID, 403, "remote_clipboard_disabled")
}

func TestRemoteHoldLeaseHTTP2(t *testing.T) {
	s, a, f := remoteHost(t)
	p := remotePhone(t, s, a, "phone")
	must(t, a.Call(t.Context(), "remote-control/update", enabled, nil))
	req := remoteRequest
	for _, ms := range []int{-1, 1, 1499, 15001} {
		req.HoldLeaseMs = ms
		p.raw("POST", "remote-desktop/session", req, nil, 400)
	}
	raw, _ := p.do("POST", "/v1/remote-desktop/session", []byte(`{"monitorIndex":0,"maxWidth":1280,"fps":30,"bitrateKbps":4000,"holdLeaseMs":0}`), nil, 200)
	if strings.Contains(string(raw), "holdLeaseMs") {
		t.Fatal("legacy response advertised a lease", string(raw))
	}
	var session rd.SessionInfo
	for _, ms := range []int{15000, 1500} {
		req.HoldLeaseMs = ms
		p.raw("POST", "remote-desktop/session", req, &session, 200)
		if session.HoldLeaseMs != ms {
			t.Fatal(session)
		}
	}
	id := session.SessionID
	remoteStream(t, p, id)
	empty := map[string]any{"sessionId": id, "events": []rd.Event{}}
	p.raw("POST", "remote-desktop/input", empty, nil, 400)
	held := holdInputs(id)
	held["keepalive"] = false
	p.raw("POST", "remote-desktop/input", held, nil, 204)
	empty["keepalive"] = true
	for range 3 {
		time.Sleep(600 * time.Millisecond)
		p.raw("POST", "remote-desktop/input", empty, nil, 204)
	}
	if !s.RemoteControlActive() || f.released() {
		t.Fatal("renewed hold expired")
	}
	deadline := time.Now().Add(4 * time.Second)
	for s.RemoteControlActive() && time.Now().Before(deadline) {
		time.Sleep(10 * time.Millisecond)
	}
	if !f.released() || s.RemoteControlActive() || f.running.Load() != 0 || s.power.Active() != 0 {
		t.Fatal("lease expiry did not release both inputs and stop capture")
	}
	p.raw("POST", "remote-desktop/input", empty, nil, 404)
}

func TestRemoteControlTeardown(t *testing.T) {
	for _, cause := range []string{"disable", "stop", "disconnect", "replace", "revoke", "shutdown", "locked"} {
		t.Run(cause, func(t *testing.T) {
			s, a, f := remoteHost(t)
			p := remotePhone(t, s, a, "phone")
			must(t, a.Call(t.Context(), "remote-control/update", enabled, nil))
			id := remoteStart(t, p)
			res := remoteStream(t, p, id)
			p.raw("POST", "remote-desktop/input", holdInputs(id), nil, 204)
			ended := make(chan struct{})
			go func() { _, _ = io.Copy(io.Discard, res.Body); close(ended) }()
			switch cause {
			case "disable", "stop":
				must(t, a.Call(t.Context(), "remote-control/"+cause, nil, nil))
			case "disconnect":
				res.Body.Close()
			case "locked":
				f.locked.Store(true)
			case "replace":
				next := remoteStart(t, p)
				if next == id || !f.released() || s.power.Active() != 1 {
					t.Fatal("replacement failed")
				}
				p.raw("POST", "remote-desktop/stop", map[string]string{"sessionId": next}, nil, 204)
			case "revoke":
				must(t, a.Call(t.Context(), "revoke", admin.ID{ID: "phone"}, nil))
			case "shutdown":
				must(t, s.Close())
			}
			select {
			case <-ended:
			case <-time.After(2 * time.Second):
				t.Fatal("stream still running")
			}
			deadline := time.Now().Add(2 * time.Second)
			for s.RemoteControlActive() && time.Now().Before(deadline) {
				time.Sleep(5 * time.Millisecond)
			}
			if !f.released() || s.RemoteControlActive() || f.running.Load() != 0 || s.power.Active() != 0 {
				t.Fatal("session resource leak")
			}
		})
	}
}

func TestBlockedClipboardRevocation(t *testing.T) {
	s, a, f := remoteHost(t)
	f.reading, f.resume = make(chan struct{}), make(chan struct{})
	defer close(f.resume)
	p := remotePhone(t, s, a, "phone")
	must(t, a.Call(t.Context(), "remote-control/update", enabled, nil))
	id := remoteStart(t, p)
	p.raw("POST", "remote-desktop/input", holdInputs(id), nil, 204)
	done := make(chan struct{})
	go func() {
		defer close(done)
		res, err := p.http.Get("https://" + p.addr + "/v1/remote-desktop/clipboard?sessionId=" + id)
		if err == nil {
			res.Body.Close()
			if res.StatusCode == 200 {
				t.Error("returned clipboard after revoke")
			}
		}
	}()
	select {
	case <-f.reading:
	case <-time.After(3 * time.Second):
		t.Fatal("clipboard did not start")
	}
	ctx, cancel := context.WithTimeout(t.Context(), 2*time.Second)
	defer cancel()
	must(t, a.Call(ctx, "revoke", admin.ID{ID: "phone"}, nil))
	if s.RemoteControlActive() || !f.released() {
		t.Fatal("inputs held after revocation")
	}
	select {
	case <-done:
	case <-ctx.Done():
		t.Fatal("request still blocked")
	}
}

func TestDisplaySnapshotHTTP2(t *testing.T) {
	s, a, f := remoteHost(t)
	p := remotePhone(t, s, a, "phone")
	must(t, a.Call(t.Context(), "remote-control/update", enabled, nil))
	var info rd.RemoteInfo
	p.raw("GET", "remote-desktop", nil, &info, 200)
	req := remoteRequest
	req.DisplayID = info.Monitors[0].DisplayID
	if req.DisplayID == "" {
		t.Fatal("missing display identity")
	}
	var session rd.SessionInfo
	p.raw("POST", "remote-desktop/session", req, &session, 200)
	f.swapped.Store(true)
	var problem map[string]string
	p.raw("POST", "remote-desktop/session", req, &problem, 409)
	f.swapped.Store(false)
	if problem["code"] != "monitor_changed" || f.starts.Load() != 1 || f.running.Load() != 1 {
		t.Fatal(problem, f.starts.Load(), f.running.Load())
	}
	remoteStream(t, p, session.SessionID).Body.Close()
	remoteStart(t, p) // legacy request
}
