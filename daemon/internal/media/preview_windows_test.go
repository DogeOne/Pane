package media

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"image"
	"image/color"
	"image/draw"
	"image/jpeg"
	"image/png"
	"os"
	"path/filepath"
	"sync"
	"testing"
	"time"

	"pane/daemon/internal/files"
)

func checkJPEG(t *testing.T, p Preview, w, h int) image.Image {
	t.Helper()
	im, err := jpeg.Decode(bytes.NewReader(decode(t, p.Data)))
	must(t, err)
	if im.Bounds() != image.Rect(0, 0, w, h) || p.ContentType != "image/jpeg" {
		t.Fatalf("unexpected %q dimensions %v, expected %dx%d", p.ContentType, im.Bounds(), w, h)
	}
	return im
}

func TestImageThumbnail(t *testing.T) {
	b := newBench(t, func(t *testing.T, root string) string {
		im := image.NewRGBA(image.Rect(0, 0, 400, 800))
		draw.Draw(im, im.Bounds(), image.NewUniform(color.RGBA{R: 255, A: 255}), image.Point{}, draw.Src)
		f, err := os.Create(filepath.Join(root, "photo.png"))
		must(t, err)
		must(t, png.Encode(f, im))
		must(t, f.Close())
		return "photo.png"
	}, Config{})
	for _, size := range []int{64, 320, 512} {
		p, err := b.Thumbnail(t.Context(), ThumbnailRequest{b.src, size})
		must(t, err)
		if p.Source != b.src || p.Width != size/2 || p.Height != size || p.DurationMs != 0 {
			t.Fatal("incorrect portrait dimensions or source")
		}
		im := checkJPEG(t, p, p.Width, p.Height)
		r, g, bl, _ := im.At(1, 1).RGBA()
		if r < 60000 || g > 5000 || bl > 5000 {
			t.Fatal("wrong thumbnail color")
		}
	}
	_, err := b.Filmstrip(t.Context(), FilmstripRequest{Source: b.src})
	if !errors.Is(err, ErrMedia) {
		t.Fatalf("still image as video returned %v", err)
	}
}

func TestVideoPreviewsReverifyCache(t *testing.T) {
	b := newBench(t, shortMovie("mp4", false, 4, 4), Config{})
	thumb := func(src Source) (Preview, error) { return b.Thumbnail(t.Context(), ThumbnailRequest{src, 160}) }
	film := func(src Source) (Preview, error) { return b.Filmstrip(t.Context(), FilmstripRequest{Source: src}) }
	p, err := thumb(b.src)
	must(t, err)
	if p.DurationMs != 4000 || p.Width != 160 || p.Height != 90 {
		t.Fatalf("thumbnail %dx%d at %d", p.Width, p.Height, p.DurationMs)
	}
	checkJPEG(t, p, 160, 90)
	start := time.Now()
	strip, err := film(b.src)
	must(t, err)
	t.Logf("4s clip, 4 tiles in %s", time.Since(start))
	if strip.DurationMs != 4000 || strip.FrameWidth != 160 || strip.FrameHeight != 90 || strip.Cols != 4 || strip.Rows != 1 || len(strip.TimestampsMs) != 4 {
		t.Fatalf("bad filmstrip geometry %d x %d, %d x %d, duration %d", strip.Cols, strip.Rows, strip.FrameWidth, strip.FrameHeight, strip.DurationMs)
	}
	for i, ms := range strip.TimestampsMs {
		if ms != int64(i)*1000 {
			t.Fatalf("tile %d at %d", i, ms)
		}
	}
	checkJPEG(t, strip, 640, 90)
	checkWriter(t, b, true)
	b.audit.check(t)
	for _, run := range []func(Source) (Preview, error){thumb, film} {
		other, err := b.engine.registry.Stat(b.device, files.Path("share", "short.mp4"))
		must(t, err)
		for _, src := range []Source{b.src, {other.FileID, other.Version}} {
			out, err := run(src)
			must(t, err)
			if out.Source != src || out.Data == "" || len(b.audit.pids) > 0 {
				t.Fatal("cache miss or reused the wrong grant")
			}
		}
		changed := b.src
		changed.Version.MtimeUnixNano++
		if _, err := run(changed); !errors.Is(err, files.VersionMismatch) {
			t.Fatalf("stale version returned %v", err)
		}
	}
	r := b.engine.registry
	must(t, r.Add("denied", b.root, files.Permissions{Stat: true}))
	current, err := r.Stat(b.device, files.Path("share", "short.mp4"))
	must(t, err)
	for _, run := range []func(Source) (Preview, error){thumb, film} {
		if _, err := run(Source{current.FileID, current.Version}); !errors.Is(err, files.AccessDenied) {
			t.Fatalf("denied preview returned %v", err)
		}
	}
	must(t, r.Remove("denied"))
	current, err = r.Stat(b.device, files.Path("share", "short.mp4"))
	must(t, err)
	must(t, os.WriteFile(filepath.Join(b.root, "short.mp4"), []byte("changed"), 0600))
	for _, run := range []func(Source) (Preview, error){thumb, film} {
		if _, err := run(Source{current.FileID, current.Version}); !errors.Is(err, files.VersionMismatch) {
			t.Fatalf("modified file returned %v", err)
		}
	}
	if len(b.audit.pids) != 0 {
		t.Fatal("denied request started tools")
	}
}

func TestPreviewFramePositions(t *testing.T) {
	// Seven increasing gray steps make row order, seeking and a black
	// intro observable in both the short and range-seeking pipelines.
	for _, step := range []int{1, 3} {
		t.Run(fmt.Sprintf("%ds", step*7), func(t *testing.T) {
			b := newBench(t, func(t *testing.T, root string) string {
				filter := fmt.Sprintf("nullsrc=s=160x90:r=10:d=%d,geq=lum='16+floor(N/%d)*32':cb=128:cr=128", step*7, step*10)
				tool(t, "ffmpeg", "-nostdin", "-f", "lavfi", "-i", filter, "-c:v", "libx264", "-g", "20", "-preset", "ultrafast", filepath.Join(root, "movie.mp4"))
				return "movie.mp4"
			}, Config{})
			thumb, err := b.Thumbnail(t.Context(), ThumbnailRequest{b.src, 160})
			must(t, err)
			check := func(c color.Color, step int) {
				t.Helper()
				got := int(color.GrayModel.Convert(c).(color.Gray).Y)
				if delta := got - step*37; delta < -6 || delta > 6 {
					t.Fatalf("step %d has gray level %d", step, got)
				}
			}
			check(checkJPEG(t, thumb, 160, 90).At(80, 45), 1)
			strip, err := b.Filmstrip(t.Context(), FilmstripRequest{Source: b.src, FrameCount: 7, FrameWidth: 81})
			must(t, err)
			im := checkJPEG(t, strip, 7*81, 46)
			for i := range 7 {
				check(im.At(i*81+40, 23), i)
			}
		})
	}
}

func TestMatroskaDurationTag(t *testing.T) {
	for _, tc := range []struct {
		tag          string
		offset, want int64
	}{
		{"00:00:03", 0, 3000},
		{"00:00:33.000000000", 30000, 3000},
		{"25:02:03.1235", 0, 90123124},
		{"00:00:03", 4000, 0},
		{"00:60:00", 0, 0},
		{"00:00:60", 0, 0},
		{"00:00:03.", 0, 0},
		{"00:00:03.5s", 0, 0},
		{"999999999999:01:00", 0, 0},
		{"N/A", 0, 0},
	} {
		if got := matroskaDurationMs(tc.tag, tc.offset); got != tc.want {
			t.Errorf("duration tag %q at offset %d: got %d, want %d", tc.tag, tc.offset, got, tc.want)
		}
	}
}

func TestFilmstripMissingStreamDuration(t *testing.T) {
	// Matroska tags include the leading timestamp offset. The audio-only
	// tail must never be included in the filmstrip timeline.
	for _, offset := range []string{"0", "30"} {
		t.Run("offset"+offset, func(t *testing.T) {
			b := newBench(t, func(t *testing.T, root string) string {
				tool(t, "ffmpeg", "-nostdin", "-f", "lavfi", "-i", "color=white:s=160x90:r=30:d=3",
					"-f", "lavfi", "-i", "anullsrc=r=48000:d=4", "-c:v", "libx264", "-preset", "ultrafast", "-c:a", "pcm_s16le",
					"-output_ts_offset", offset, filepath.Join(root, "tail.mkv"))
				return "tail.mkv"
			}, Config{})
			strip, err := b.Filmstrip(t.Context(), FilmstripRequest{Source: b.src})
			must(t, err)
			im := checkJPEG(t, strip, 640, 90)
			if strip.DurationMs != 3000 || len(strip.TimestampsMs) != 4 || strip.TimestampsMs[3] != 2250 ||
				color.GrayModel.Convert(im.At(560, 45)).(color.Gray).Y < 245 {
				t.Errorf("unexpected video tail: duration %d, times %v", strip.DurationMs, strip.TimestampsMs)
			}
			start, end := int64(2000), int64(5000)
			window, err := b.Filmstrip(t.Context(), FilmstripRequest{Source: b.src, StartMs: &start, EndMs: &end})
			must(t, err)
			if window.DurationMs != 3000 || len(window.TimestampsMs) != 8 {
				t.Fatalf("wrong clipped duration %d, times %v", window.DurationMs, window.TimestampsMs)
			}
			for i, ms := range window.TimestampsMs {
				if ms != start+int64(i)*125 || ms >= 3000 {
					t.Fatalf("incorrect window %v", window.TimestampsMs)
				}
			}
		})
	}
}

func TestFilmstripAccurateLongGOP(t *testing.T) {
	// Fixed 25 s GOPs deliberately miss every 15.25 s sample after zero.
	b := newBench(t, func(t *testing.T, root string) string {
		tool(t, "ffmpeg", "-nostdin", "-f", "lavfi", "-i", "nullsrc=s=160x90:r=10:d=61,geq=lum='16+219*T/61':cb=128:cr=128",
			"-c:v", "libx264", "-preset", "ultrafast", "-g", "250", "-sc_threshold", "0", filepath.Join(root, "ramp.mp4"))
		return "ramp.mp4"
	}, Config{})
	strip, err := b.Filmstrip(t.Context(), FilmstripRequest{Source: b.src, FrameCount: 4})
	must(t, err)
	im := checkJPEG(t, strip, 640, 90)
	if strip.DurationMs != 61000 || len(strip.TimestampsMs) != 4 {
		t.Fatalf("duration %d, times %v", strip.DurationMs, strip.TimestampsMs)
	}
	for i, ms := range strip.TimestampsMs {
		got := int(color.GrayModel.Convert(im.At(i*160+80, 45)).(color.Gray).Y)
		want := int(ms * 255 / strip.DurationMs)
		if ms != int64(i)*15250 || got < want-4 || got > want+4 {
			t.Errorf("tile %d at %d ms has gray %d, want %d", i, ms, got, want)
		}
	}
}

func TestFilmstripLongRangeSeeks(t *testing.T) {
	b := newBench(t, func(t *testing.T, root string) string {
		tool(t, "ffmpeg", "-nostdin", "-f", "lavfi", "-i", "testsrc2=size=160x90:rate=1:duration=7200", "-c:v", "libx264", "-preset", "ultrafast", "-g", "10", filepath.Join(root, "movie.mp4"))
		return "movie.mp4"
	}, Config{})
	start := time.Now()
	strip, err := b.Filmstrip(t.Context(), FilmstripRequest{Source: b.src})
	must(t, err)
	t.Logf("2h synthetic movie, 120 tiles in %s, %d JPEG bytes", time.Since(start), len(decode(t, strip.Data)))
	if strip.DurationMs != 7200000 || len(strip.TimestampsMs) != 120 || strip.TimestampsMs[119] != 7140000 {
		t.Fatalf("duration %d timestamps %v", strip.DurationMs, strip.TimestampsMs)
	}
	checkJPEG(t, strip, 1200, 816)
	b.audit.check(t)
}

func TestFilmstripCancellationReapsWorkers(t *testing.T) {
	b := newBench(t, shortMovie("mp4", false, 18, 18), Config{})
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	observe := b.engine.observeProcess
	var once sync.Once
	b.engine.observeProcess = func(name string, pid uint32) {
		observe(name, pid)
		if name == "ffmpeg" {
			once.Do(cancel)
		}
	}
	_, err := b.Filmstrip(ctx, FilmstripRequest{Source: b.src, FrameCount: 40, FrameWidth: 240})
	if !errors.Is(err, context.Canceled) {
		t.Fatalf("cancel returned %v", err)
	}
	b.audit.check(t)
	checkWriter(t, b, true)
	// The listing ID must still work for playback.
	call[OriginalBytes](t, b.Peer, TailRead{"tail_read", b.src, 8})
}

func TestPreviewCacheBounds(t *testing.T) {
	c := newPreviewCache(2, 8)
	a, b, d := previewKey{width: 1}, previewKey{width: 2}, previewKey{width: 3}
	c.put(a, Preview{Data: "a"})
	c.put(b, Preview{Data: "bb"})
	c.get(a)
	c.put(d, Preview{Data: "ccc"})
	if _, ok := c.get(b); ok || c.bytes != 4 {
		t.Fatal("incorrect LRU entry eviction")
	}
	c.put(b, Preview{Data: "12345678"})
	if _, ok := c.get(a); ok || c.bytes != 8 || len(c.index) != 1 {
		t.Fatal("incorrect byte eviction")
	}
	c.put(a, Preview{Data: "123456789"})
	if _, ok := c.get(a); ok || c.bytes != 8 {
		t.Fatal("cached oversized value")
	}
}
