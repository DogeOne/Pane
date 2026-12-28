package server

import (
	"bytes"
	"context"
	"encoding/json/v2"
	"errors"
	"fmt"
	"image"
	"image/color"
	"image/jpeg"
	"image/png"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"testing"
	"time"

	"pane/daemon/internal/admin"
	"pane/daemon/internal/crypto"
	"pane/daemon/internal/files"
	"pane/daemon/internal/media"
	"pane/daemon/internal/transfer"
)

func TestBrowseQueryAndPages(t *testing.T) {
	x := setupPhone(t, false)
	root := t.TempDir()
	must(t, os.Mkdir(filepath.Join(root, "folder"), 0700))
	for i := 1; i <= 257; i++ {
		must(t, os.WriteFile(filepath.Join(root, fmt.Sprintf("第%d集.mp4", i)), make([]byte, i), 0600))
	}
	must(t, x.a.Call(t.Context(), "share/add", admin.Share{ID: "shows", Path: root, Permissions: files.Permissions{Browse: true}}, nil))
	req := map[string]any{"kind": "browse", "target": transfer.SharePath{ShareID: "shows"}}
	for _, query := range []string{"sortBy=wat", "sortBy=", "sortBy=Name", "sortOrder=", "sortOrder=down", "sortBy=name&sortBy=size", "sortOrder=asc&sortOrder=asc", "sortBy=type&unknown=x", "sortBy=%xx", "sortBy=modified;foo=x"} {
		x.p.post("/v1/files/browse?"+query, "control", req, nil, 400, nil)
	}
	var first page
	x.p.call("files/browse", req, &first)
	if len(first.Entries) != 256 || first.Next != "256" || first.Entries[0].Name != "folder" || first.Entries[2].Name != "第2集.mp4" || first.Entries[10].Name != "第10集.mp4" {
		t.Fatal("unexpected default order or cursor")
	}
	for _, query := range []string{"?sortBy=size&sortOrder=desc", "?sortOrder=desc", "?sortBy=type&sortOrder=asc", "?sortBy=modified"} {
		var sorted page
		x.p.call("files/browse"+query, req, &sorted)
		if len(sorted.Entries) != 256 || sorted.Entries[0].Name != "folder" || sorted.Next != "256" {
			t.Fatalf("unexpected first page for %s", query)
		}
		if (query == "?sortOrder=desc" || query == "?sortBy=size&sortOrder=desc") && sorted.Entries[1].Name != "第257集.mp4" {
			t.Fatalf("expected largest on first page for %s", query)
		}
	}
	req["cursor"] = first.Next
	var last page
	x.p.call("files/browse?sortBy=size&sortOrder=desc", req, &last)
	if len(last.Entries) != 2 || last.Next != "" || last.Entries[0].Name != "第2集.mp4" || last.Entries[1].Name != "第1集.mp4" {
		t.Fatal("unexpected last page")
	}
}

func TestMediaPreviewHTTP(t *testing.T) {
	x := setupPhone(t, true)
	imagePath := filepath.Join(x.share.Path, "portrait.png")
	f, err := os.Create(imagePath)
	must(t, err)
	must(t, png.Encode(f, image.NewRGBA(image.Rect(0, 0, 360, 640))))
	must(t, f.Close())
	must(t, os.WriteFile(filepath.Join(x.share.Path, "fake.mp4"), []byte("not media"), 0600))
	photo := x.p.statFile("portrait.png")
	video := x.p.stat()
	bad := x.p.statFile("fake.mp4")

	for _, path := range []string{"media/thumbnail", "media/filmstrip"} {
		x.p.raw("POST", path, bad, nil, 422)
		x.p.raw("POST", path+"?size=320", video, nil, 400)
		x.p.raw("POST", path, map[string]any{"fileId": video.FileID}, nil, 400)
		for _, tc := range []struct {
			k string
			v any
		}{
			{"extra", true}, {"maxSize", 0}, {"maxSize", 63}, {"maxSize", 513}, {"maxSize", nil},
			{"frameCount", 0}, {"frameCount", 3}, {"frameCount", 41}, {"frameWidth", 79}, {"frameWidth", 241}, {"frameWidth", 80.5},
		} {
			x.p.raw("POST", path, map[string]any{"fileId": video.FileID, "fileVersion": video.Version, tc.k: tc.v}, nil, 400)
		}
	}
	x.p.raw("POST", "media/filmstrip", photo, nil, 422)
	check := func(path string, src media.Source, w, h int) media.Preview {
		t.Helper()
		req, err := json.Marshal(src)
		must(t, err)
		data, _ := x.p.do("POST", "/v1/media/"+path, req, nil, 200)
		preview, err := crypto.DecodeWire[media.Preview](data)
		must(t, err)
		raw, err := crypto.Decode(preview.Data)
		must(t, err)
		im, err := jpeg.Decode(bytes.NewReader(raw))
		must(t, err)
		if preview.Source != src || preview.ContentType != "image/jpeg" || im.Bounds() != image.Rect(0, 0, w, h) {
			t.Fatalf("wrong %s JPEG or source %v", path, im.Bounds())
		}
		if path == "thumbnail" {
			if preview.Width != w || preview.Height != h || preview.FrameWidth != 0 || len(preview.TimestampsMs) != 0 {
				t.Fatal("wrong thumbnail fields")
			}
		} else {
			if preview.Width != 0 || preview.Height != 0 || preview.FrameWidth != 160 || preview.FrameHeight != 90 || preview.Cols*preview.FrameWidth != w || preview.Rows*preview.FrameHeight != h || len(preview.TimestampsMs) != 24 {
				t.Fatal("wrong sprite fields")
			}
			for i, ms := range preview.TimestampsMs {
				if ms != int64(i)*500 {
					t.Fatalf("wrong timestamp %d at tile %d", ms, i)
				}
			}
		}
		return preview
	}
	if check("thumbnail", photo, 180, 320).DurationMs != 0 {
		t.Fatal("photo has a duration")
	}
	for range 2 {
		if check("thumbnail", video, 320, 180).DurationMs != 12000 || check("filmstrip", video, 960, 360).DurationMs != 12000 {
			t.Fatal("wrong video duration")
		}
	}
	var customized media.Preview
	x.p.raw("POST", "media/filmstrip", map[string]any{"fileId": video.FileID, "fileVersion": video.Version, "frameWidth": 81, "frameCount": 7}, &customized, 200)
	if customized.FrameWidth != 81 || len(customized.TimestampsMs) != 7 || customized.Rows != 2 {
		t.Fatal("ignored filmstrip options")
	}
	requireWritable(t, filepath.Join(x.share.Path, "movie.mp4"))
	for _, src := range []media.Source{photo, video} {
		stale := src
		stale.Version.Size++
		var denied files.Rejection
		x.p.raw("POST", "media/thumbnail", stale, &denied, 403)
		if denied != files.Reject(files.VersionMismatch) {
			t.Fatal(denied)
		}
	}
	must(t, x.a.Call(t.Context(), "share/add", admin.Share{ID: "deny", Path: x.share.Path, Permissions: files.Permissions{Stat: true}}, nil))
	for _, path := range []string{"media/thumbnail", "media/filmstrip"} {
		var denied files.Rejection
		x.p.raw("POST", path, video, &denied, 403)
		if denied.Kind != "file_error" {
			t.Fatal(denied)
		}
		x.p.raw("POST", path, x.p.stat(), &denied, 403)
		if denied != files.Reject(files.AccessDenied) {
			t.Fatal(denied)
		}
	}
	must(t, x.a.Call(t.Context(), "share/remove", admin.ID{ID: "deny"}, nil))
	src := x.p.stat()
	must(t, os.WriteFile(filepath.Join(x.share.Path, "movie.mp4"), []byte("changed"), 0600))
	for _, path := range []string{"media/thumbnail", "media/filmstrip"} {
		var denied files.Rejection
		x.p.raw("POST", path, src, &denied, 403)
		if denied != files.Reject(files.VersionMismatch) {
			t.Fatal(denied)
		}
	}
}

func TestFilmstripHTTPVideoTail(t *testing.T) {
	for _, tc := range []struct {
		name       string
		video, fps int
		audio      string
		count      int
	}{
		{"longer-audio", 3, 30, "3.2", 0},
		{"past-last-frame", 16, 1, "16", 40},
	} {
		t.Run(tc.name, func(t *testing.T) {
			x := setupPhone(t, false)
			// Only the last second is white. Blank or missing trailing cells
			// must not pass merely because the JPEG has the correct size.
			video := fmt.Sprintf("nullsrc=s=160x90:r=%d:d=%d,geq=lum='if(gte(T,%d),235,16)':cb=128:cr=128", tc.fps, tc.video, tc.video-1)
			cmd := exec.CommandContext(t.Context(), "ffmpeg", "-nostdin", "-v", "error", "-f", "lavfi", "-i", video,
				"-f", "lavfi", "-i", "anullsrc=r=48000:d="+tc.audio, "-c:v", "libx264", "-preset", "ultrafast", "-c:a", "aac", filepath.Join(x.share.Path, "tail.mp4"))
			if out, err := cmd.CombinedOutput(); err != nil {
				t.Fatal(err, string(out))
			}
			src := x.p.statFile("tail.mp4")
			var strip media.Preview
			x.p.raw("POST", "media/filmstrip", media.FilmstripRequest{Source: src, FrameCount: tc.count}, &strip, 200)
			count := tc.count
			if count == 0 {
				count = 24
			}
			if strip.DurationMs != int64(tc.video*1000) || len(strip.TimestampsMs) != count {
				t.Fatalf("duration %d ms, timestamps %v", strip.DurationMs, strip.TimestampsMs)
			}
			raw, err := crypto.Decode(strip.Data)
			must(t, err)
			sheet, err := jpeg.Decode(bytes.NewReader(raw))
			must(t, err)
			if strip.Cols != 6 || strip.Rows != (count+5)/6 || sheet.Bounds() != image.Rect(0, 0, strip.Cols*160, strip.Rows*90) {
				t.Fatalf("unexpected sprite geometry %v", sheet.Bounds())
			}
			for i, ms := range strip.TimestampsMs {
				if ms != int64(i)*strip.DurationMs/int64(count) {
					t.Fatalf("tile %d at %d ms", i, ms)
				}
				if ms >= strip.DurationMs-1000 {
					c := sheet.At(i%strip.Cols*160+80, i/strip.Cols*90+45)
					if gray := color.GrayModel.Convert(c).(color.Gray).Y; gray < 245 {
						t.Fatalf("tile %d at %d ms has gray %d, want white", i, ms, gray)
					}
				}
			}
		})
	}
}

func TestPreviewSlotsIsolatePlayback(t *testing.T) {
	x := setupPhone(t, true)
	s, p := x.s, x.p
	src := p.stat()
	fill := func(slots chan struct{}) func() {
		for range cap(slots) {
			slots <- struct{}{}
		}
		return func() {
			for range cap(slots) {
				<-slots
			}
		}
	}
	freeThumb := fill(s.thumb)
	p.raw("POST", "media/thumbnail", src, nil, 429)
	p.raw("POST", "media/subtitle", subtitleRequest{src, "2"}, nil, 429)
	p.raw("POST", "media/filmstrip", src, nil, 200)
	freeFilm := fill(s.filmstrip)
	p.raw("POST", "media/filmstrip", src, nil, 429)
	var tail media.OriginalBytes
	p.call("media/tail-read", media.TailRead{Kind: "tail_read", Source: src, Length: 8}, &tail)
	if tail.FileID != src.FileID || p.stat().Version != src.Version {
		t.Fatal("playback or control was blocked")
	}
	freeThumb()
	freePlayback := fill(s.playback)
	p.raw("POST", "media/thumbnail", src, nil, 200)
	p.raw("POST", "media/subtitle", subtitleRequest{src, "2"}, nil, 422)
	freeFilm()
	p.raw("POST", "media/filmstrip", src, nil, 200)
	freePlayback()
	p.call("media/tail-read", media.TailRead{Kind: "tail_read", Source: src, Length: 8}, &tail)
	if tail.FileID != src.FileID || tail.Data != crypto.Encode(x.data[len(x.data)-8:]) {
		t.Fatal("playback grant lost")
	}
}

func TestCancelHTTPFilmstrip(t *testing.T) {
	x := setupPhone(t, true)
	src := x.p.stat()
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	data, err := json.Marshal(media.FilmstripRequest{Source: src, FrameCount: 40, FrameWidth: 240})
	must(t, err)
	req, err := http.NewRequestWithContext(ctx, "POST", "https://"+x.p.addr+"/v1/media/filmstrip", bytes.NewReader(data))
	must(t, err)
	done := make(chan error, 1)
	go func() {
		resp, err := x.p.http.Do(req)
		if resp != nil {
			resp.Body.Close()
		}
		done <- err
	}()
	deadline := time.Now().Add(5 * time.Second)
	// Do not race the share-read open with a test writer. The media
	// cancellation test independently waits for a live decoder PID.
	for len(x.s.filmstrip) == 0 || x.s.power.Active() == 0 {
		if time.Now().After(deadline) {
			t.Fatal("filmstrip did not start")
		}
		time.Sleep(time.Millisecond)
	}
	cancel()
	if err := <-done; !errors.Is(err, context.Canceled) {
		t.Fatal(err)
	}
	deadline = time.Now().Add(3 * time.Second)
	for len(x.s.filmstrip) != 0 || x.s.power.Active() != 0 {
		if time.Now().After(deadline) {
			t.Fatal("canceled request still holds slot or power lease")
		}
		time.Sleep(time.Millisecond)
	}
	requireWritable(t, filepath.Join(x.share.Path, "movie.mp4"))
	x.p.raw("POST", "media/thumbnail", src, nil, 200)
}
