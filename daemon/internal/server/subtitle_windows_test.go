package server

import (
	"bytes"
	"os"
	"os/exec"
	"path/filepath"
	"testing"

	"pane/daemon/internal/admin"
	"pane/daemon/internal/crypto"
	"pane/daemon/internal/files"
)

func TestProbeAndSubtitleHTTP(t *testing.T) {
	x := setupPhone(t, false)
	dir := x.share.Path
	srt := filepath.Join(dir, "text.srt")
	must(t, os.WriteFile(srt, []byte("1\n00:00:00,500 --> 00:00:01,200\nHello 字幕\n"), 0600))
	// An empty presentation composition and end segment identify a PGS track.
	sup := filepath.Join(dir, "bitmap.sup")
	must(t, os.WriteFile(sup, []byte{
		'P', 'G', 0, 1, 95, 144, 0, 0, 0, 0, 0x16, 0, 11, 1, 64, 0, 180, 16, 0, 2, 0, 0, 0, 0,
		'P', 'G', 0, 1, 95, 144, 0, 0, 0, 0, 0x80, 0, 0,
	}, 0600))
	cmd := exec.CommandContext(t.Context(), "ffmpeg", "-nostdin", "-v", "error",
		"-f", "lavfi", "-i", "color=s=160x90:r=10:d=2", "-f", "lavfi", "-i", "sine=d=2",
		"-i", srt, "-f", "sup", "-i", sup, "-map", "0:v", "-map", "1:a", "-map", "1:a", "-map", "2:s", "-map", "3:s",
		"-c:v", "libx264", "-preset", "ultrafast", "-c:a", "pcm_s16le", "-c:s", "copy",
		"-metadata:s:a:0", "language=eng", "-metadata:s:a:1", "language=zho", "-metadata:s:s:0", "language=zho",
		filepath.Join(dir, "tracks.mkv"))
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatal(err, string(out))
	}
	src := x.p.statFile("tracks.mkv")
	var probe struct {
		Tracks []map[string]any `json:"tracks"`
	}
	x.p.raw("POST", "media/probe", src, &probe, 200)
	tracks := probe.Tracks
	if len(tracks) != 5 || tracks[0]["width"] != float64(160) || tracks[1]["language"] != "eng" ||
		tracks[2]["language"] != "zho" || tracks[3]["index"] != float64(3) ||
		tracks[3]["codec_type"] != "subtitle" || tracks[3]["codec_name"] != "subrip" ||
		tracks[3]["language"] != "zho" || tracks[3]["tags"].(map[string]any)["language"] != "zho" ||
		tracks[3]["subtitleKind"] != "text" || tracks[4]["subtitleKind"] != "bitmap" {
		t.Fatalf("unexpected tracks: %v", tracks)
	}
	if _, ok := tracks[0]["language"]; ok {
		t.Fatal("empty language must be omitted")
	}
	if _, ok := tracks[1]["subtitleKind"]; ok {
		t.Fatal("audio must omit subtitleKind")
	}
	const route = "media/subtitle"
	req := subtitleRequest{src, "3"}
	var reply subtitleResponse
	x.p.raw("POST", route, req, &reply, 200)
	data, err := crypto.Decode(reply.Data)
	must(t, err)
	if reply.subtitleRequest != req || reply.ContentType != "text/vtt" || !bytes.HasPrefix(data, []byte("WEBVTT")) ||
		!bytes.Contains(data, []byte("00:00.500 --> 00:01.200")) || !bytes.Contains(data, []byte("Hello 字幕")) {
		t.Fatalf("unexpected WebVTT: %+v %q", reply, data)
	}
	for _, id := range []string{"1", "4", "99", "default"} {
		x.p.raw("POST", route, subtitleRequest{src, id}, nil, 422)
	}
	x.p.raw("POST", route, subtitleRequest{src, "bad id"}, nil, 400)
	x.p.raw("POST", route, src, nil, 400)
	x.p.raw("POST", route, map[string]any{"fileId": src.FileID, "fileVersion": src.Version, "trackId": "3", "extra": 1}, nil, 400)
	stale := req
	stale.Version.Size++
	var denied files.Rejection
	x.p.raw("POST", route, stale, &denied, 403)
	if denied != files.Reject(files.VersionMismatch) {
		t.Fatal(denied)
	}
	req.Source = x.p.statFile("tracks.mkv")
	must(t, x.a.Call(t.Context(), "share/remove", admin.ID{ID: "movies"}, nil))
	x.p.raw("POST", route, req, &denied, 403)
}
