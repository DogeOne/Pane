package server

import (
	"bytes"
	"encoding/json/v2"
	"os"
	"path/filepath"
	"testing"

	"golang.org/x/text/encoding/simplifiedchinese"
	"pane/daemon/internal/admin"
	"pane/daemon/internal/crypto"
	"pane/daemon/internal/files"
	"pane/daemon/internal/media"
)

func TestSidecarsHTTP2(t *testing.T) {
	x := trashFixture(t)
	permissions := x.share.Permissions
	permissions.Preview = true
	update := func() {
		t.Helper()
		must(t, x.a.Call(t.Context(), "share/update", admin.ShareUpdate{ID: "movies", Permissions: permissions}, nil))
	}
	update()
	write := func(name string, data []byte) {
		t.Helper()
		must(t, os.WriteFile(filepath.Join(x.share.Path, name), data, 0600))
	}
	const cue = "你好，世界"
	srt, err := simplifiedchinese.GBK.NewEncoder().Bytes([]byte("1\n00:00:00,500 --> 00:00:01,200\n" + cue + "\n"))
	must(t, err)
	write("Movie.mkv", []byte("video"))
	write("Movie.zh.srt", srt)
	write("Movie.en.vtt", []byte("\xef\xbb\xbfWEBVTT\n\n00:00.500 --> 00:01.200\nHello\n"))
	write("Other.srt", srt)
	write("Movie.hidden.srt", srt)
	write("Movie.big.srt", nil)
	must(t, os.Truncate(filepath.Join(x.share.Path, "Movie.big.srt"), files.MaxSidecarBytes+1))
	x.tag(t, "Movie.hidden.srt")
	const list = "media/sidecars"
	const vtt = "media/sidecar-vtt"
	video := x.p.statFile("Movie.mkv")
	query, err := json.Marshal(video)
	must(t, err)
	raw, _ := x.p.do("POST", "/v1/"+list, query, nil, 200)
	items, err := crypto.DecodeWire[sidecarList](raw)
	must(t, err)
	if len(items.Sidecars) != 2 {
		t.Fatalf("%s", raw)
	}
	var subtitle media.Source
	for _, item := range items.Sidecars {
		ref := media.Source{FileID: item.FileID, Version: item.Version}
		if !crypto.ValidID(ref.FileID) || ref.Version != x.p.statFile(item.Name).Version {
			t.Fatal(item)
		}
		want := ""
		switch item.Name {
		case "Movie.zh.srt":
			if item.Language != "zh" || item.Format != "srt" {
				t.Fatal(item)
			}
			subtitle = ref
			want = cue
		case "Movie.en.vtt":
			if item.Language != "en" || item.Format != "vtt" {
				t.Fatal(item)
			}
			want = "Hello"
		default:
			t.Fatal(item)
		}
		b, err := json.Marshal(ref)
		must(t, err)
		data, h := x.p.do("POST", "/v1/"+vtt, b, nil, 200)
		if h.Get("Content-Type") != "text/vtt; charset=utf-8" || h.Get("Cache-Control") != "no-store" ||
			!bytes.HasPrefix(data, []byte("WEBVTT")) || !bytes.Contains(data, []byte(want)) {
			t.Fatal(h, string(data))
		}
	}
	q := remotePhone(t, x.s, x.a, "another")
	for route, ref := range map[string]media.Source{list: video, vtt: subtitle} {
		x.p.raw("GET", route, nil, nil, 405)
		x.p.raw("POST", route+"?extra=1", ref, nil, 400)
		x.p.raw("POST", route, map[string]any{"fileId": ref.FileID, "fileVersion": ref.Version, "extra": true}, nil, 400)
		x.p.raw("POST", route, map[string]any{"fileId": ref.FileID}, nil, 400)
		q.raw("POST", route, ref, nil, 403)
		stale := ref
		stale.Version.MtimeUnixNano++
		var denied files.Rejection
		x.p.raw("POST", route, stale, &denied, 409)
		if denied != files.Reject(files.VersionMismatch) {
			t.Fatal(denied)
		}
	}
	x.p.raw("POST", vtt, video, nil, 403)
	x.p.raw("POST", vtt, x.p.statFile("Movie.big.srt"), nil, 403)
	x.p.raw("POST", vtt, x.p.statFile("Movie.hidden.srt"), nil, 403)
	x.tag(t, "Movie.zh.srt")
	x.p.raw("POST", vtt, subtitle, nil, 403)
	tag := x.tag(t, "Movie.mkv")
	x.p.raw("POST", list, video, nil, 403)
	x.p.raw("POST", "trash/restore", admin.ID{ID: tag.ID}, nil, 204)
	permissions.Browse = false
	update()
	x.p.raw("POST", list, video, nil, 403) // stale grant
	empty, err := json.Marshal(x.p.statFile("Movie.mkv"))
	must(t, err)
	raw, _ = x.p.do("POST", "/v1/"+list, empty, nil, 200)
	if string(raw) != `{"sidecars":[]}` {
		t.Fatal(string(raw))
	}
	permissions.Browse, permissions.Preview = true, false
	update()
	x.p.raw("POST", list, x.p.statFile("Movie.mkv"), nil, 403)
	x.p.raw("POST", vtt, x.p.statFile("Movie.en.vtt"), nil, 403)
	permissions.Preview = true
	update()
	live := x.p.statFile("Movie.en.vtt")
	must(t, x.a.Call(t.Context(), "share/remove", admin.ID{ID: "movies"}, nil))
	x.p.raw("POST", vtt, live, nil, 403)
}
