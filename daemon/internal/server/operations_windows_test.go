package server

import (
	"bytes"
	"os"
	"path/filepath"
	"testing"
	"time"

	"pane/daemon/internal/admin"
	"pane/daemon/internal/crypto"
	"pane/daemon/internal/files"
	"pane/daemon/internal/idempotency"
	"pane/daemon/internal/media"
	"pane/daemon/internal/store"
	"pane/daemon/internal/transfer"
)

func binding(t *testing.T, op string, body idempotency.Body) idempotency.Binding {
	t.Helper()
	digest, err := body.Digest(op)
	must(t, err)
	return idempotency.Binding{DeviceID: "phone", OpType: op, PayloadDigest: digest, TTLSeconds: 120, IssuedAt: time.Now().UTC().Format(time.RFC3339Nano), IdempotencyKey: crypto.Nonce()}
}

func TestFilesIsolationAndLedger(t *testing.T) {
	parent := t.TempDir()
	dir := filepath.Join(parent, "private")
	s, a := launch(t, dir)
	share := admin.Share{ID: "top", Path: parent, Permissions: files.Permissions{Browse: true, Stat: true, Preview: true, Download: true, Upload: true, Search: true, Organize: true, Recycle: true}}
	must(t, a.Call(t.Context(), "share/add", share, nil))
	if a.Call(t.Context(), "share/add", admin.Share{ID: "private", Path: dir, Permissions: share.Permissions}, nil) == nil {
		t.Fatal("shared private directory")
	}
	key, err := crypto.NewIdentity()
	must(t, err)
	pin, secret := pairPhone(t, s, a, "phone", key, "")
	clear(secret)
	p := connect(t, s.businessListener, key, pin)
	var list page
	p.call("files/browse", map[string]any{"kind": "browse", "target": transfer.SharePath{ShareID: "top"}}, &list)
	if len(list.Entries) != 0 {
		t.Fatal("private directory listed")
	}
	var rejection files.Rejection
	p.post("/v1/files/stat", "control", map[string]any{"kind": "stat", "target": transfer.SharePath{ShareID: "top", RelativePath: "private/admin.json"}}, &rejection, 403, nil)
	if rejection.Code != files.AccessDenied {
		t.Fatal(rejection)
	}
	dest := transfer.SharePath{ShareID: "top", RelativePath: "folder"}
	body := idempotency.Body{Target: dest, Arguments: map[string]any{}}
	b := binding(t, "mkdir", body)
	mkdir := map[string]any{"kind": "organize", "destination": dest, "binding": b}
	var r idempotency.Record
	p.call("files/organize", mkdir, &r)
	p.call("files/organize", mkdir, &r)
	if r.State != idempotency.Succeeded {
		t.Fatal(r)
	}
	conflict := transfer.SharePath{ShareID: "top", RelativePath: "other"}
	body.Target = conflict
	b.PayloadDigest, err = body.Digest("mkdir")
	must(t, err)
	var fail idempotency.Rejection
	p.post("/v1/files/organize", "control", map[string]any{"kind": "organize", "destination": conflict, "binding": b}, &fail, 409, nil)
	if fail.Code != "idempotency_conflict" {
		t.Fatal(fail)
	}
	data := bytes.Repeat([]byte("data"), 262144)
	path := transfer.SharePath{ShareID: "top", RelativePath: "folder/data.bin"}
	spec := transfer.Upload{Kind: "upload", Destination: path, Collision: "keep_both", SHA256: crypto.SHA256(data), Size: int64(len(data))}
	var ready transfer.Ready
	p.call("files/upload/start", spec, &ready)
	p.call("files/upload/chunk", transfer.UploadChunk{Kind: "upload_chunk", UploadID: ready.UploadID, Data: crypto.Encode(data), SHA256: spec.SHA256}, &ready)
	if ready.VerifiedBytes != spec.Size {
		t.Fatal(ready)
	}
	commit := transfer.Commit{Kind: "upload_commit", UploadID: ready.UploadID, SHA256: spec.SHA256, Binding: binding(t, "upload_commit", transfer.CommitBody(spec, ready.UploadID))}
	p.call("files/upload/commit", commit, &r)
	p.call("files/upload/commit", commit, &r)
	if r.State != idempotency.Succeeded {
		t.Fatal(r)
	}
	p.call("files/search", map[string]any{"kind": "search", "query": "data.bin", "target": dest}, &list)
	if len(list.Entries) != 1 {
		t.Fatal(list)
	}
	e := list.Entries[0]
	var part transfer.DownloadChunk
	p.call("files/download/chunk", transfer.Download{Kind: "download", FileID: e.FileID, Version: e.Version, Length: len(data)}, &part)
	if part.SHA256 != spec.SHA256 || part.Data != crypto.Encode(data) {
		t.Fatal("download bytes mismatch")
	}
	var done transfer.DownloadComplete
	p.call("files/download/finish", transfer.FinishDownload{Kind: "finish_download", FileID: e.FileID, Version: e.Version}, &done)
	if done.WholeFileSHA256 != spec.SHA256 {
		t.Fatal(done)
	}
	b = binding(t, "recycle", idempotency.Body{Target: path, Arguments: map[string]any{"mode": "recycle_only", "failClosed": true}})
	p.post("/v1/files/recycle", "control", map[string]any{"kind": "recoverable_delete", "target": path, "mode": "recycle_only", "failClosed": true, "binding": b}, &rejection, 403, nil)
	if rejection.Code != files.RecycleUnavailable {
		t.Fatal(rejection)
	}
	if _, err = os.Stat(filepath.Join(parent, path.RelativePath)); err != nil {
		t.Fatal("original lost")
	}
	progress := store.Progress{ShareID: "top", RelativePath: path.RelativePath, Version: e.Version, Position: 1, Duration: 2}
	p.raw("PUT", "playback/progress", progress, nil, 204)
	other, err := crypto.NewIdentity()
	must(t, err)
	_, secret = pairPhone(t, s, a, "other", other, "")
	clear(secret)
	p2 := connect(t, s.businessListener, other, pin)
	query := "playback/progress?shareId=top&relativePath=folder/data.bin"
	p2.raw("GET", query, nil, nil, 404)
	var entry files.Entry
	p.call("files/stat", map[string]any{"kind": "stat", "target": path}, &entry)
	p2.post("/v1/files/stat", "control", map[string]any{"kind": "stat", "target": map[string]string{"fileId": entry.FileID}}, &rejection, 403, nil)
	if rejection.Code != files.FileIDExpired {
		t.Fatal(rejection)
	}
	must(t, a.Call(t.Context(), "share/add", admin.Share{ID: "inner", Path: filepath.Join(parent, "folder")}, nil))
	p.raw("GET", query, nil, nil, 403)
	p.raw("PUT", "playback/progress", progress, nil, 403)
	p.call("files/search", map[string]any{"kind": "search", "target": transfer.SharePath{ShareID: "top"}, "query": "data.bin"}, &list)
	if len(list.Entries) != 0 {
		t.Fatal("forbidden search hit")
	}
}

func TestStrictRequestsAndHLSDisconnect(t *testing.T) {
	root := t.TempDir()
	video(t, root)
	s, a := launch(t, t.TempDir())
	must(t, a.Call(t.Context(), "share/add", admin.Share{ID: "movies", Path: root, Permissions: files.Permissions{Stat: true, Preview: true}}, nil))
	key, err := crypto.NewIdentity()
	must(t, err)
	pin, secret := pairPhone(t, s, a, "phone", key, "")
	clear(secret)
	p := connect(t, s.businessListener, key, pin)
	p.do("POST", "/v1/files/stat", bytes.Repeat([]byte{'x'}, 65537), nil, 413)
	msg, _ := wire(t, "control", map[string]any{"kind": "stat", "target": transfer.SharePath{ShareID: "movies"}})
	for _, data := range [][]byte{
		append(bytes.Clone(msg), []byte("{}")...),
		bytes.Replace(msg, []byte(`"kind":"stat"`), []byte(`"kind":"browse","kind":"stat"`), 1),
		bytes.Replace(msg, []byte(`"kind":"stat"`), []byte(`"kind":"stat","extra":1`), 1),
	} {
		p.do("POST", "/v1/files/stat", data, nil, 400)
	}
	p.do("POST", "/v1/files/search", msg, nil, 400)
	p.do("POST", "/v1/media/stop", []byte(`{"sessionId":"s","deviceId":"bad"}`), nil, 400)
	p.do("POST", "/revoke", nil, nil, 404)
	src := p.stat()
	bad := src
	bad.Version.Size++
	var abort media.Abort
	p.call("media/tail-read", media.TailRead{Kind: "tail_read", Source: bad, Length: 8}, &abort)
	if abort.Code != files.VersionMismatch || abort.FileID != src.FileID {
		t.Fatal(abort)
	}
	var pl media.Playlist
	p.call("media/start", media.StartPlayback{Kind: "start_playback", Source: p.stat(), Mode: "transcode", Quality: "480p", AudioTrack: "none", SubtitleTrack: "none", Delivery: media.HLS()}, &pl)
	p.raw("POST", "media/hls-playlist", map[string]string{"sessionId": pl.SessionID}, &pl, 200)
	if len(pl.Segments) == 0 || !pl.Segments[0].Ready {
		t.Fatal("empty playlist")
	}
	var seg media.HLSSegment
	p.call("media/hls-get", media.HLSGet{Kind: "hls_get", SessionID: pl.SessionID, SegmentID: pl.Segments[0].SegmentID}, &seg)
	if seg.SessionID != pl.SessionID || seg.SegmentID != pl.Segments[0].SegmentID || len(seg.Data) == 0 {
		t.Fatal("missing segment")
	}
	p.http.CloseIdleConnections()
	awaitRelease(t, s, root)
}
