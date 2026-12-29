package server

import (
	"bytes"
	"context"
	"encoding/binary"
	"io"
	"net/http"
	"sync/atomic"
	"testing"
	"time"

	"pane/daemon/internal/admin"
	rd "pane/daemon/internal/remotedesktop"
)

type testAudio struct {
	unavailable, fail atomic.Bool
	running           atomic.Int32
}

func (a *testAudio) Available() bool { return !a.unavailable.Load() }
func (a *testAudio) Capture(ctx context.Context, emit func(rd.AudioFrame) error) error {
	a.running.Add(1)
	defer a.running.Add(-1)
	if a.fail.Load() {
		return rd.ErrAudioUnavailable
	}
	for _, f := range []rd.AudioFrame{
		{Flags: rd.AudioFlagConfig, Payload: []byte{0x11, 0x90}},
		{Flags: rd.AudioFlagFrame, PTSMicros: 0x0102030405, Payload: []byte{0x21, 0x10, 0x56}},
	} {
		if err := emit(f); err != nil {
			return err
		}
	}
	<-ctx.Done()
	return ctx.Err()
}

func checkAudioFrame(t *testing.T, r io.Reader, flag byte, pts uint64, want []byte) {
	t.Helper()
	var h [13]byte
	_, err := io.ReadFull(r, h[:])
	must(t, err)
	if h[0] != flag || binary.LittleEndian.Uint64(h[1:]) != pts || binary.LittleEndian.Uint32(h[9:]) != uint32(len(want)) {
		t.Fatalf("audio header %x", h)
	}
	got := make([]byte, len(want))
	_, err = io.ReadFull(r, got)
	must(t, err)
	if !bytes.Equal(got, want) {
		t.Fatal(got)
	}
}

func getAudio(t *testing.T, p *phoneClient, id string) *http.Response {
	t.Helper()
	res, err := p.http.Get("https://" + p.addr + "/v1/remote-desktop/audio?sessionId=" + id)
	must(t, err)
	t.Cleanup(func() { res.Body.Close() })
	if res.StatusCode != 200 || res.ProtoMajor != 2 || res.Header.Get("Content-Type") != "application/octet-stream" ||
		res.Header.Get("Cache-Control") != "no-store" || res.Header.Get("X-Pane-Audio-Codec") != "aac" ||
		res.Header.Get("X-Pane-Audio-Sample-Rate") != "48000" || res.Header.Get("X-Pane-Audio-Channels") != "2" {
		t.Fatal(res.Status, res.Header)
	}
	checkAudioFrame(t, res.Body, 1, 0, []byte{0x11, 0x90})
	checkAudioFrame(t, res.Body, 2, 0x0102030405, []byte{0x21, 0x10, 0x56})
	return res
}

func TestRemoteAudioHTTP2(t *testing.T) {
	s, a, f := remoteHost(t)
	p, q := remotePhone(t, s, a, "phone"), remotePhone(t, s, a, "other")
	var desc rd.RemoteInfo
	p.raw("GET", "remote-desktop", nil, &desc, 200)
	if desc.AllowAudio || !desc.AudioSupported {
		t.Fatal(desc)
	}
	must(t, a.Call(t.Context(), "remote-control/update", enabled, nil))
	const session = "remote-desktop/session"
	const route = "remote-desktop/audio?sessionId="
	req := remoteRequest
	req.EnableAudio = true
	start := func(want bool) string {
		t.Helper()
		var info rd.SessionInfo
		p.raw("POST", session, req, &info, 200)
		if info.AllowAudio != want {
			t.Fatal(info)
		}
		return info.SessionID
	}
	denied := func(peer *phoneClient, id string, status int, code string) {
		t.Helper()
		var problem map[string]string
		peer.raw("GET", route+id, nil, &problem, status)
		if len(problem) != 1 || problem["code"] != code {
			t.Fatal(problem)
		}
	}
	id := start(false)
	denied(p, id, 403, "remote_audio_disabled")
	must(t, a.Call(t.Context(), "remote-control/update", admin.RemoteControlUpdate{AllowAudio: new(true)}, nil))
	denied(p, id, 403, "remote_audio_disabled")
	denied(p, remoteStart(t, p), 403, "remote_audio_disabled") // legacy omission
	body := map[string]any{"monitorIndex": 0, "maxWidth": 1280, "fps": 30, "bitrateKbps": 4000, "enableAudio": false}
	var off rd.SessionInfo
	p.raw("POST", session, body, &off, 200)
	denied(p, off.SessionID, 403, "remote_audio_disabled")
	for _, bad := range []any{nil, "true", 0} {
		body["enableAudio"] = bad
		p.raw("POST", session, body, nil, 400)
	}
	f.audio.unavailable.Store(true)
	denied(p, start(false), 503, "audio_unavailable")
	f.audio.unavailable.Store(false)
	id = start(true)
	p.raw("GET", "remote-desktop", nil, &desc, 200)
	if !desc.AllowAudio || !desc.AudioSupported {
		t.Fatal(desc)
	}
	video := remoteStream(t, p, id)
	denied(q, id, 404, "session_not_found")
	p.raw("GET", route+id+"&sessionId=x", nil, nil, 400)
	p.raw("POST", "remote-desktop/audio", req, nil, 405)
	f.audio.fail.Store(true)
	denied(p, id, 503, "audio_unavailable")
	f.audio.fail.Store(false)
	res := getAudio(t, p, id)
	denied(p, id, 409, "audio_attached")
	checkAudioFrame(t, res.Body, 4, 0, nil)
	res.Body.Close()
	deadline := time.Now().Add(3 * time.Second)
	for f.audio.running.Load() != 0 && time.Now().Before(deadline) {
		time.Sleep(5 * time.Millisecond)
	}
	if f.audio.running.Load() != 0 || f.running.Load() != 1 {
		t.Fatal("audio disconnect affected video")
	}
	res = getAudio(t, p, id)
	must(t, a.Call(t.Context(), "remote-control/update", admin.RemoteControlUpdate{AllowAudio: new(false)}, nil))
	denied(p, id, 403, "remote_audio_disabled")
	var b [1]byte
	if n, err := res.Body.Read(b[:]); n != 0 || err == nil {
		t.Fatal("audio survived disable")
	}
	if f.audio.running.Load() != 0 || f.running.Load() != 1 || !s.RemoteControlActive() {
		t.Fatal("live disable affected video")
	}
	heartbeat, err := rd.ReadPacket(video.Body)
	must(t, err)
	if heartbeat.Flags != 0 || len(heartbeat.Payload) != 0 {
		t.Fatal("video heartbeat missing")
	}
}

func TestRemoteAudioTeardown(t *testing.T) {
	for _, cause := range []string{"stop", "revoke"} {
		t.Run(cause, func(t *testing.T) {
			s, a, f := remoteHost(t)
			p := remotePhone(t, s, a, "phone")
			v := enabled
			v.AllowAudio = true
			must(t, a.Call(t.Context(), "remote-control/update", v, nil))
			req := remoteRequest
			req.EnableAudio = true
			var info rd.SessionInfo
			p.raw("POST", "remote-desktop/session", req, &info, 200)
			remoteStream(t, p, info.SessionID)
			res := getAudio(t, p, info.SessionID)
			done := make(chan struct{})
			go func() { io.Copy(io.Discard, res.Body); close(done) }()
			if cause == "revoke" {
				must(t, a.Call(t.Context(), "revoke", admin.ID{ID: "phone"}, nil))
			} else {
				p.raw("POST", "remote-desktop/stop", map[string]string{"sessionId": info.SessionID}, nil, 204)
			}
			select {
			case <-done:
			case <-time.After(3 * time.Second):
				t.Fatal("audio stream still attached")
			}
			if f.audio.running.Load() != 0 || f.running.Load() != 0 || s.RemoteControlActive() || s.power.Active() != 0 {
				t.Fatal("session survived teardown")
			}
		})
	}
}
