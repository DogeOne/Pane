package server

import (
	"bytes"
	"encoding/json/v2"
	"os"
	"path/filepath"
	"testing"
	"time"

	"golang.org/x/net/http2"

	"pane/daemon/internal/admin"
	"pane/daemon/internal/crypto"
	"pane/daemon/internal/files"
	"pane/daemon/internal/idempotency"
	"pane/daemon/internal/media"
	"pane/daemon/internal/scheduler"
	"pane/daemon/internal/transfer"
)

type fixture struct {
	s     *Server
	a     *admin.Client
	p     *phoneClient
	key   *crypto.Identity
	pin   string
	share admin.Share
	data  []byte
}

func setupPhone(t *testing.T, mp4 bool) *fixture {
	t.Helper()
	root := t.TempDir()
	var data []byte
	if mp4 {
		data = video(t, root)
	} else {
		data = bytes.Repeat([]byte("seek"), 64<<10)
		must(t, os.WriteFile(filepath.Join(root, "movie.mp4"), data, 0600))
	}
	s, a := launch(t, t.TempDir())
	share := admin.Share{ID: "movies", Path: root, Permissions: files.Permissions{Stat: true, Preview: true, Upload: true, Organize: true}}
	must(t, a.Call(t.Context(), "share/add", share, nil))
	key, err := crypto.NewIdentity()
	must(t, err)
	pin, secret := pairPhone(t, s, a, "phone", key, "")
	clear(secret)
	return &fixture{s, a, connect(t, s.businessListener, key, pin), key, pin, share, data}
}

func (s *blockedStream) resume() {
	t := s.p.t
	t.Helper()
	must(t, s.WriteWindowUpdate(0, 1<<20))
	must(t, s.WriteWindowUpdate(1, 1<<20))
}

// A PING acknowledgment establishes that the server processed the extra
// credit. A reset must leave the connection usable without leaking any DATA.
func (s *blockedStream) checkAlive() {
	t := s.p.t
	t.Helper()
	must(t, s.conn.SetDeadline(time.Now().Add(3*time.Second)))
	must(t, s.WritePing(false, [8]byte{}))
	for {
		frame, err := s.ReadFrame()
		must(t, err)
		switch f := frame.(type) {
		case *http2.PingFrame:
			if f.IsAck() {
				return
			}
		case *http2.DataFrame:
			t.Fatal("DATA after cancellation")
		case *http2.GoAwayFrame:
			t.Fatal("connection closed")
		}
	}
}

func (s *blockedStream) expectReset(cancel bool) {
	t := s.p.t
	t.Helper()
	must(t, s.conn.SetDeadline(time.Now().Add(3*time.Second)))
	reset, ack := false, !cancel
	for !reset || !ack {
		frame, err := s.ReadFrame()
		must(t, err)
		switch f := frame.(type) {
		case *http2.RSTStreamFrame:
			if f.StreamID != 1 {
				t.Fatal("wrong stream reset", f.StreamID)
			}
			reset = true
		case *http2.MetaHeadersFrame:
			if f.StreamID != 3 || f.PseudoValue("status") != "204" {
				t.Fatal("cancel response", f)
			}
			ack = true
		case *http2.DataFrame:
			t.Fatal("unexpected DATA on blocked stream")
		}
	}
	s.resume()
	s.checkAlive()
}

func beginUpload(t *testing.T, p *phoneClient, data []byte) transfer.Commit {
	t.Helper()
	spec := transfer.Upload{Kind: "upload", Destination: transfer.SharePath{ShareID: "movies", RelativePath: "staged.bin"}, Collision: "keep_both", SHA256: crypto.SHA256(data), Size: int64(len(data))}
	var start transfer.Ready
	p.call("files/upload/start", spec, &start)
	return transfer.Commit{Kind: "upload_commit", UploadID: start.UploadID, SHA256: spec.SHA256, Binding: binding(t, "upload_commit", transfer.CommitBody(spec, start.UploadID))}
}

func uploadBytes(t *testing.T, p *phoneClient, id string, offset int64, data []byte) {
	t.Helper()
	var r transfer.Ready
	p.call("files/upload/chunk", transfer.UploadChunk{Kind: "upload_chunk", UploadID: id, Offset: offset, Data: crypto.Encode(data), SHA256: crypto.SHA256(data)}, &r)
	if r.VerifiedBytes != offset+int64(len(data)) {
		t.Fatal(r)
	}
}

func TestRevokeTabletPreservesPhoneUploadAndRange(t *testing.T) {
	x := setupPhone(t, false)
	key, err := crypto.NewIdentity()
	must(t, err)
	pin, secret := pairPhone(t, x.s, x.a, "tablet", key, "")
	clear(secret)
	tablet := connect(t, x.s.businessListener, key, pin)
	tablet.stat()
	data := []byte("phone upload")
	commit := beginUpload(t, x.p, data)
	uploadBytes(t, x.p, commit.UploadID, 0, data[:1])
	stream := x.p.stalled(x.p.stat())
	must(t, x.a.Call(t.Context(), "revoke", admin.ID{ID: "tablet"}, nil))
	uploadBytes(t, x.p, commit.UploadID, 1, data[1:])
	var record idempotency.Record
	x.p.call("files/upload/commit", commit, &record)
	got, err := os.ReadFile(filepath.Join(x.share.Path, "staged.bin"))
	must(t, err)
	if record.State != idempotency.Succeeded || !bytes.Equal(got, data) {
		t.Fatal(record)
	}
	stream.resume()
	body := stream.first
	for {
		frame, err := stream.ReadFrame()
		must(t, err)
		if f, ok := frame.(*http2.DataFrame); ok {
			body = append(body, f.Data()...)
			if f.StreamEnded() {
				break
			}
		} else if _, ok := frame.(*http2.RSTStreamFrame); ok {
			t.Fatal("unrelated range reset")
		}
	}
	m, err := scheduler.Decode(body)
	must(t, err)
	var b media.OriginalBytes
	must(t, json.Unmarshal(m.Payload, &b))
	if m.RequestID != stream.id || b.Data != crypto.Encode(x.data[:128<<10]) {
		t.Fatal("range corrupted")
	}
	connect(t, x.s.businessListener, key, pin).reject()
}

func TestVersionChangeResetsBlockedRange(t *testing.T) {
	x := setupPhone(t, false)
	src := x.p.stat()
	stream := x.p.stalled(src)
	future := time.Now().Add(time.Hour)
	must(t, os.Chtimes(filepath.Join(x.share.Path, "movie.mp4"), future, future))
	stream.expectReset(false)
	awaitRelease(t, x.s, x.share.Path)
	var a media.Abort
	x.p.call("media/original-range", media.OriginalRange{Kind: "original_range", Source: src, Length: 1}, &a)
	if a.Code != files.VersionMismatch || a.FileID != src.FileID {
		t.Fatal(a)
	}
}

func TestMediaAbortsDrainedAcrossReaderEvictions(t *testing.T) {
	x := setupPhone(t, false)
	var original *client
	for i := 0; i < 150; i++ {
		src := x.p.stat()
		var b media.OriginalBytes
		x.p.call("media/original-range", media.OriginalRange{Kind: "original_range", Source: src, Length: 1}, &b)
		if b.Data != crypto.Encode(x.data[:1]) {
			t.Fatal(i, b)
		}
		x.s.mu.Lock()
		var current *client
		for _, c := range x.s.clients {
			current = c
		}
		n := len(x.s.clients)
		x.s.mu.Unlock()
		if n != 1 || original != nil && original != current {
			t.Fatal("changed HTTP/2 socket", i)
		}
		original = current
	}
	_, headers := x.p.do("GET", "/v1/diagnostics", nil, nil, 200)
	if epoch := headers.Get("Pane-Media-Cache-Epoch"); epoch == "" || epoch == "0" {
		t.Fatal("idle grant invalidations not signaled")
	}
}

func TestCancelBlockedRangeThroughFlush(t *testing.T) {
	x := setupPhone(t, false)
	src := x.p.stat()
	stream := x.p.stalled(src)
	if x.s.power.Active() == 0 {
		t.Fatal("missing lease while range blocked")
	}
	data, _ := wire(t, "control", media.Cancel{Kind: "cancel", Target: stream.id})
	stream.request(3, "cancel", data)
	stream.expectReset(true)
	until := time.Now().Add(2 * time.Second)
	for x.s.power.Active() != 0 && time.Now().Before(until) {
		time.Sleep(10 * time.Millisecond)
	}
	if x.s.power.Active() != 0 {
		t.Fatal("cancelled stream lease retained")
	}
	var b media.OriginalBytes
	x.p.call("media/original-range", media.OriginalRange{Kind: "original_range", Source: src, Length: 1}, &b)
	if b.Data != crypto.Encode(x.data[:1]) {
		t.Fatal("cancel retired grant")
	}
}

func TestResetStartReleasesExactSession(t *testing.T) {
	x := setupPhone(t, true)
	stream := x.p.stall("start", media.StartPlayback{Kind: "start_playback", Source: x.p.stat(), Mode: "transcode", Quality: "480p", AudioTrack: "none", SubtitleTrack: "none", Delivery: media.FMP4()})
	if x.s.power.Active() < 2 {
		t.Fatal("missing transcode or response lease")
	}
	must(t, stream.WriteRSTStream(1, http2.ErrCodeCancel))
	stream.checkAlive()
	awaitRelease(t, x.s, x.share.Path)
	init := x.p.start(x.p.stat())
	x.p.raw("POST", "media/stop", map[string]string{"sessionId": init.SessionID}, nil, 204)
	awaitRelease(t, x.s, x.share.Path)
	stream.checkAlive()
}

// Pull one complete response on the same connection without granting any
// stream credit to the blocked first start.
func (stream *blockedStream) segment(streamID uint32, path string, req any) media.FMP4Segment {
	t := stream.p.t
	t.Helper()
	must(t, stream.conn.SetDeadline(time.Now().Add(30*time.Second)))
	data, id := wire(t, "playback", req)
	stream.request(streamID, path, data)
	must(t, stream.WriteWindowUpdate(0, scheduler.MaxMessage))
	must(t, stream.WriteWindowUpdate(streamID, scheduler.MaxMessage))
	var body []byte
readResponse:
	for {
		frame, err := stream.ReadFrame()
		must(t, err)
		switch f := frame.(type) {
		case *http2.MetaHeadersFrame:
			if f.StreamID != streamID || f.PseudoValue("status") != "200" {
				t.Fatal("replacement failed", f)
			}
		case *http2.DataFrame:
			if f.StreamID != streamID {
				t.Fatal("unexpected DATA", f.StreamID)
			}
			body = append(body, f.Data()...)
			if f.StreamEnded() {
				break readResponse
			}
		case *http2.RSTStreamFrame:
			t.Fatal("premature reset", f.StreamID)
		}
	}
	m, err := scheduler.Decode(body)
	must(t, err)
	var segment media.FMP4Segment
	must(t, json.Unmarshal(m.Payload, &segment))
	if m.RequestID != id || segment.Kind != "fmp4_segment" || segment.SessionID == "" || segment.Data == "" {
		t.Fatal("missing segment", path)
	}
	return segment
}

func requireWritable(t *testing.T, path string) {
	t.Helper()
	f, err := os.OpenFile(path, os.O_WRONLY, 0)
	must(t, err)
	must(t, f.Close())
}

func TestResetOldStartPreservesReplacement(t *testing.T) {
	for _, variant := range []string{"same-grant", "fresh-stat", "different-file"} {
		t.Run(variant, func(t *testing.T) {
			resetOldStart(t, variant)
		})
	}
}

func resetOldStart(t *testing.T, variant string) {
	x := setupPhone(t, true)
	original := filepath.Join(x.share.Path, "movie.mp4")
	replacement := original
	if variant == "different-file" {
		replacement = filepath.Join(x.share.Path, "other.mp4")
		syntheticMP4(t, replacement, "8")
	}
	first := x.p.stat()
	req := media.StartPlayback{Kind: "start_playback", Source: first, Mode: "transcode", Quality: "480p", AudioTrack: "none", SubtitleTrack: "none", Delivery: media.FMP4()}
	stream := x.p.stall("start", req)
	if variant != "same-grant" {
		req.Source = x.p.statFile(filepath.Base(replacement))
		if req.FileID == first.FileID {
			t.Fatal("stat reused the old grant")
		}
	}
	init := stream.segment(3, "start", req)
	if init.Type != "init" || init.Sequence != 0 {
		t.Fatal("missing replacement init")
	}
	if variant == "different-file" {
		// The switch alone must release A, even if stream 1 never resets.
		requireWritable(t, original)
	}
	must(t, stream.WriteRSTStream(1, http2.ErrCodeCancel))
	stream.checkAlive()
	until := time.Now().Add(2 * time.Second)
	for x.s.power.Active() > 1 && time.Now().Before(until) {
		time.Sleep(10 * time.Millisecond)
	}
	if x.s.power.Active() != 1 {
		t.Fatal("replacement lease lost")
	}
	stopID := uint32(5)
	if variant == "different-file" {
		part := stream.segment(5, "fmp4-get", media.FMP4Get{Kind: "fmp4_get", SessionID: init.SessionID, Sequence: 1})
		if part.Type != "media" || part.SessionID != init.SessionID || part.Sequence != 1 || part.Timeline.Duration != 8000 {
			t.Fatal("replacement playback failed", part.Timeline)
		}
		requireWritable(t, original)
		if x.s.power.Active() == 0 {
			t.Fatal("replacement stopped prematurely")
		}
		stopID = 7
	}
	stop, err := json.Marshal(map[string]string{"sessionId": init.SessionID})
	must(t, err)
	stream.request(stopID, "stop", stop)
	for {
		frame, err := stream.ReadFrame()
		must(t, err)
		if f, ok := frame.(*http2.MetaHeadersFrame); ok && f.StreamID == stopID {
			if f.PseudoValue("status") != "204" {
				t.Fatal("replacement session lost", f)
			}
			break
		}
	}
	requireWritable(t, replacement)
	if n := x.s.power.Active(); n != 0 {
		t.Fatalf("power leases after stop: %d", n)
	}
	stream.checkAlive()
}
