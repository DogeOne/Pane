package media

import (
	"bytes"
	"encoding/json/v2"
	"errors"
	"image/color"
	"path/filepath"
	"testing"

	"pane/daemon/internal/crypto"
	"pane/daemon/internal/files"
)

func TestAdaptiveFilmstripPlan(t *testing.T) {
	for _, tc := range []struct {
		span         int64
		window       bool
		count, width int
		maxStep      int64
	}{
		{1_000, false, 4, 160, 250},
		{10_000, false, 10, 160, 1_000},
		{15_000, false, 15, 160, 1_000},
		{15_001, false, 8, 160, 2_000},
		{45_000, false, 23, 160, 2_000},
		{60_000, false, 30, 160, 2_000},
		{60_001, false, 24, 160, 5_000},
		{300_000, false, 60, 120, 5_000},
		{600_000, false, 96, 120, 6_250},
		{600_001, false, 60, 120, 12_000},
		{1_200_000, false, 100, 120, 12_000},
		{1_800_000, false, 120, 120, 15_000},
		{1_800_001, false, 96, 120, 30_000},
		{5_400_000, false, 120, 120, 45_000},
		{10_000, true, 8, 160, 1_250},
		{60_000, true, 30, 160, 2_000},
		{60_001, true, 13, 160, 5_000},
		{300_000, true, 60, 120, 5_000},
		{360_000, true, 60, 120, 6_000},
		{360_001, true, 37, 160, 10_000},
		{900_000, true, 60, 120, 15_000},
	} {
		key := previewKey{hasWindow: tc.window}
		if tc.window {
			key.startMs = 300_000
			key.endMs = key.startMs + tc.span + 60_000
		}
		// When both audio and the requested window overrun the video,
		// choose density and timestamps from the playable portion alone.
		duration := key.startMs + tc.span
		p, err := planFilmstrip(previewMeta{duration: duration + 10_000, videoDuration: duration}, key)
		must(t, err)
		if p.span != tc.span || p.duration != duration || len(p.times) != tc.count || p.width != tc.width {
			t.Fatalf("span %d window %t: wrong plan %+v", tc.span, tc.window, p)
		}
		for i, ms := range p.times {
			next := duration
			if i+1 < len(p.times) {
				next = p.times[i+1]
			}
			if ms != key.startMs+tc.span*int64(i)/int64(tc.count) || next <= ms || next-ms > tc.maxStep {
				t.Fatalf("span %d window %t: bad interval at tile %d: %d..%d", tc.span, tc.window, i, ms, next)
			}
		}
	}
}

func TestFilmstripTinySpans(t *testing.T) {
	const duration = 12_000
	for span := int64(1); span <= 120; span++ {
		key := previewKey{hasWindow: true, startMs: duration - span, endMs: 300_000}
		for _, count := range []int{0, 4, 8, 40, 120} {
			key.count = count
			plan, err := planFilmstrip(previewMeta{duration: duration}, key)
			if int64(count) > span {
				if !errors.Is(err, ErrMedia) {
					t.Fatalf("span %d, explicit count %d: got %v, want ErrMedia", span, count, err)
				}
				continue
			}
			must(t, err)
			want := count
			if want == 0 {
				want = min(8, int(span))
			}
			if len(plan.times) != want || plan.times[0] != key.startMs {
				t.Fatalf("span %d, count %d: got %v", span, count, plan.times)
			}
			for i, ms := range plan.times {
				if ms >= duration || i > 0 && ms <= plan.times[i-1] {
					t.Fatalf("span %d, count %d: invalid timeline %v", span, count, plan.times)
				}
			}
		}
	}
}

func TestFilmstripMaxGeometryNoise(t *testing.T) {
	b := newBench(t, func(t *testing.T, root string) string {
		tool(t, "ffmpeg", "-nostdin", "-f", "lavfi", "-i", "nullsrc=s=240x480:r=1:d=1,geq=lum='if(gt(random(1),0.5),235,16)':cb=128:cr=128",
			"-c:v", "libx264", "-preset", "ultrafast", "-qp", "0", filepath.Join(root, "noisy.mp4"))
		return "noisy.mp4"
	}, Config{})
	strip, err := b.Filmstrip(t.Context(), FilmstripRequest{Source: b.src, FrameCount: 120, FrameWidth: 240})
	must(t, err)
	raw := decode(t, strip.Data)
	if len(raw) > maxPayload || strip.FrameWidth != 240 || strip.FrameHeight != 480 || len(strip.TimestampsMs) != 120 {
		t.Fatalf("unexpected %dx%d cells, %d frames, %d bytes", strip.FrameWidth, strip.FrameHeight, len(strip.TimestampsMs), len(raw))
	}
	checkJPEG(t, strip, 2400, 5760)
	t.Logf("maximum geometry JPEG: %d bytes", len(raw))
}

func TestFilmstripWire(t *testing.T) {
	src := Source{FileID: "grant", Version: files.FileVersion{FileID: "file"}}
	base, err := json.Marshal(src)
	must(t, err)
	decode := func(extra string) (FilmstripRequest, error) {
		raw := string(base[:len(base)-1]) + extra + "}"
		return crypto.DecodeWire[FilmstripRequest]([]byte(raw))
	}
	global, err := decode("")
	must(t, err)
	if global.Source != src || global.StartMs != nil || global.EndMs != nil {
		t.Fatal(global)
	}
	for _, extra := range []string{`,"startMs":0,"endMs":300000`, `,"startMs":300000,"endMs":600000`} {
		req, err := decode(extra)
		must(t, err)
		raw, err := json.Marshal(req)
		must(t, err)
		if req.StartMs == nil || req.EndMs == nil || *req.EndMs-*req.StartMs != 300_000 || !bytes.Contains(raw, []byte(extra)) {
			t.Fatalf("lost window %s in %s", extra, raw)
		}
	}
	for _, extra := range []string{
		`,"startMs":null,"endMs":null`, `,"startMs":null,"endMs":1`, `,"startMs":0,"endMs":null`,
		`,"startMs":0`, `,"endMs":30000`, `,"startMs":-1,"endMs":1`,
		`,"startMs":15,"endMs":15`, `,"startMs":15,"endMs":10`,
		`,"frameCount":0`, `,"frameCount":3`, `,"frameCount":121`, `,"frameWidth":79`, `,"frameWidth":241`,
	} {
		if _, err := decode(extra); !errors.Is(err, crypto.ErrWire) {
			t.Errorf("invalid options %s returned %v", extra, err)
		}
	}
}

func TestFilmstripWindowsAndCache(t *testing.T) {
	// A single keyframe and a continuous ramp reveal stale cache entries,
	// keyframe-only seeks and windows accidentally decoded from the intro.
	b := newBench(t, func(t *testing.T, root string) string {
		tool(t, "ffmpeg", "-nostdin", "-f", "lavfi", "-i", "nullsrc=s=160x90:r=10:d=60,geq=lum='16+219*T/60':cb=128:cr=128",
			"-c:v", "libx264", "-preset", "ultrafast", "-g", "600", "-sc_threshold", "0", filepath.Join(root, "ramp.mp4"))
		return "ramp.mp4"
	}, Config{})
	for pass := range 2 {
		for _, tc := range []struct {
			start, end                         int64
			count, width, wantCount, wantWidth int
		}{
			{0, 0, 0, 0, 30, 160},
			{0, 30_000, 0, 0, 15, 160},
			{15_000, 45_000, 0, 0, 15, 160},
			{15_000, 23_000, 0, 0, 8, 160},
			{52_000, 75_000, 0, 0, 8, 160},
			{15_000, 23_000, 40, 0, 40, 160},
			{15_000, 23_000, 41, 0, 41, 120},
			{15_000, 23_000, 41, 240, 41, 240},
			{0, 0, 120, 0, 120, 120},
		} {
			req := FilmstripRequest{Source: b.src, FrameCount: tc.count, FrameWidth: tc.width}
			end := int64(60_000)
			if tc.end != 0 {
				req.StartMs, req.EndMs = &tc.start, &tc.end
				end = min(end, tc.end)
			}
			strip, err := b.Filmstrip(t.Context(), req)
			must(t, err)
			if strip.DurationMs != 60_000 || len(strip.TimestampsMs) != tc.wantCount || strip.FrameWidth != tc.wantWidth ||
				strip.Cols != min(tc.wantCount, 10) || strip.Rows != (tc.wantCount+9)/10 || len(decode(t, strip.Data)) >= maxPayload {
				t.Fatalf("incorrect dimensions or timeline for %+v: %dx%d, %d ms, %v", tc, strip.Cols, strip.Rows, strip.DurationMs, strip.TimestampsMs)
			}
			im := checkJPEG(t, strip, strip.FrameWidth*strip.Cols, strip.FrameHeight*strip.Rows)
			for i, ms := range strip.TimestampsMs {
				x := i%strip.Cols*strip.FrameWidth + strip.FrameWidth/2
				y := i/strip.Cols*strip.FrameHeight + strip.FrameHeight/2
				got := int64(color.GrayModel.Convert(im.At(x, y)).(color.Gray).Y)
				want := ms * 255 / strip.DurationMs
				if ms != tc.start+(end-tc.start)*int64(i)/int64(tc.wantCount) || got < want-4 || got > want+4 {
					t.Fatalf("%+v tile %d at %d ms has gray %d, want %d", tc, i, ms, got, want)
				}
			}
			if pass == 0 {
				if len(b.audit.pids) < 2 || end-tc.start <= 15_000 && len(b.audit.pids) != 2 {
					t.Fatalf("unexpected number of probe and decoder processes for %+v: %d", tc, len(b.audit.pids))
				}
				b.audit.check(t)
			} else if len(b.audit.pids) != 0 || len(b.audit.addrs) != 0 {
				t.Fatalf("cache hit started feeder or tools for %+v", tc)
			}
			strip.TimestampsMs[0] = -1 // Mutating the result must leave cached times intact.
		}
	}
	for _, start := range []int64{60_000, 61_000} {
		end := int64(80_000)
		_, err := b.Filmstrip(t.Context(), FilmstripRequest{Source: b.src, StartMs: &start, EndMs: &end})
		if !errors.Is(err, ErrMedia) {
			t.Fatalf("window starting at %d returned %v", start, err)
		}
	}
}

func TestFilmstripTransportWindow(t *testing.T) {
	// The last keyframe is at 10 s. Seeking straight to 12 s in this
	// unindexed stream skips it, leaving no frames for the window.
	b := newBench(t, func(t *testing.T, root string) string {
		tool(t, "ffmpeg", "-nostdin", "-f", "lavfi", "-i", "nullsrc=s=160x90:r=10:d=18,geq=lum='16+219*T/18':cb=128:cr=128",
			"-c:v", "libx264", "-preset", "ultrafast", "-g", "100", "-sc_threshold", "0", filepath.Join(root, "ramp.ts"))
		return "ramp.ts"
	}, Config{})
	start, end := int64(12_000), int64(18_000)
	strip, err := b.Filmstrip(t.Context(), FilmstripRequest{Source: b.src, StartMs: &start, EndMs: &end})
	must(t, err)
	im := checkJPEG(t, strip, 8*160, 90)
	for i, ms := range strip.TimestampsMs {
		got := int64(color.GrayModel.Convert(im.At(i*160+80, 45)).(color.Gray).Y)
		want := ms * 255 / end
		if ms != start+int64(i)*750 || got < want-4 || got > want+4 {
			t.Fatalf("tile %d at %d ms has gray %d, want %d", i, ms, got, want)
		}
	}
}
