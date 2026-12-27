package media

import (
	"fmt"
	"os"
	"path/filepath"
	"testing"
)

func shortMovie(ext string, offset bool, video, audio int) func(*testing.T, string) string {
	return func(t *testing.T, root string) string {
		args := []string{"-f", "lavfi", "-i", fmt.Sprintf("testsrc2=size=320x180:rate=25:duration=%d", video),
			"-f", "lavfi", "-i", fmt.Sprintf("sine=frequency=440:sample_rate=48000:duration=%d", audio),
			"-c:v", "libx264", "-preset", "ultrafast", "-g", "25", "-sc_threshold", "0", "-c:a", "aac"}
		if offset {
			args = append(args, "-output_ts_offset", "30")
		}
		name := "short." + ext
		tool(t, "ffmpeg", append(args, filepath.Join(root, name))...)
		return name
	}
}

type capture struct {
	data     []byte
	id, ext  string
	timeline Timeline
}

func captureStream(t *testing.T, b *bench, req StartPlayback) capture {
	t.Helper()
	var c capture
	if req.Delivery.Format == "fmp4" {
		init := call[FMP4Segment](t, b.Peer, req)
		c = capture{decode(t, init.Data), init.SessionID, "mp4", init.Timeline}
		for i := int64(1); ; i++ {
			segment := call[FMP4Segment](t, b.Peer, FMP4Get{"fmp4_get", c.id, i})
			c.data = append(c.data, decode(t, segment.Data)...)
			c.timeline = segment.Timeline
			if segment.Last {
				break
			}
		}
	} else {
		first := call[Playlist](t, b.Peer, req)
		c.id, c.ext = first.SessionID, "ts"
		s := b.lookup("player", c.id)
		if s == nil {
			t.Fatal("HLS start closed")
		}
		waitUntil(t, func() bool {
			s.mu.Lock()
			defer s.mu.Unlock()
			return s.eos || s.ctx.Err() != nil
		})
		must(t, s.ctx.Err())
		list, err := b.Playlist("player", c.id)
		must(t, err)
		c.timeline = list.Timeline
		for _, part := range list.Segments {
			segment := call[HLSSegment](t, b.Peer, HLSGet{"hls_get", c.id, part.SegmentID})
			c.data = append(c.data, decode(t, segment.Data)...)
		}
	}
	if c.timeline.WindowStart != req.Target || c.timeline.Position != req.Target || c.timeline.WindowEnd != c.timeline.Duration {
		t.Fatalf("incorrect window for %d: %+v", req.Target, c.timeline)
	}
	if _, err := b.Position("player", c.id, c.timeline.Duration); err != nil {
		t.Fatalf("EOS position: %v", err)
	}
	return c
}

func checkAV(t *testing.T, c capture) {
	t.Helper()
	tracks := measure(t, c.data, c.ext).Streams
	video, vOK := millis(tracks[0].StartTime)
	audio, aOK := millis(tracks[1].StartTime)
	if !vOK || !aOK {
		t.Fatal("missing track presentation time")
	}
	if c.ext == "ts" {
		video -= 1000
		audio -= 1000
	}
	closeMS(t, video, 0, 45)
	closeMS(t, audio, 0, 30)
	closeMS(t, video, audio, 65)
	t.Logf("%s target=%d first video/audio=%d/%d ms window end=%d", c.ext, c.timeline.WindowStart, video, audio, c.timeline.WindowEnd)
}

func TestPrerollSeeks(t *testing.T) {
	for _, tc := range []struct {
		ext    string
		offset bool
		times  []int64
	}{
		{"ts", false, []int64{3700, 3250}},
		{"ts", true, []int64{1500}},
		{"mp4", false, []int64{3999}},
	} {
		t.Run(fmt.Sprintf("%s-offset-%t", tc.ext, tc.offset), func(t *testing.T) {
			b := newBench(t, shortMovie(tc.ext, tc.offset, 4, 4), Config{DisableHardware: true})
			for _, target := range tc.times {
				for _, delivery := range []Delivery{FMP4(), HLS()} {
					req := request(b.src, target)
					req.Delivery = delivery
					checkAV(t, captureStream(t, b, req))
				}
			}
		})
	}
}

func TestFirstFrameOffsets(t *testing.T) {
	for _, name := range []string{"delayed.mp4", "vfr.mp4"} {
		t.Run(name, func(t *testing.T) {
			b := newBench(t, func(t *testing.T, dir string) string {
				args := []string{"-f", "lavfi", "-i", "testsrc2=size=320x180:rate=25:duration=5",
					"-f", "lavfi", "-i", "sine=frequency=440:sample_rate=48000:duration=5"}
				if name == "delayed.mp4" {
					args = append([]string{"-itsoffset", "0.64"}, args...)
					args = append(args, "-t", "5")
				} else {
					// Frame 24 spans 960..1960 ms across the missing frames.
					args = append(args, "-vf", "select='not(between(n,25,48))'")
				}
				tool(t, "ffmpeg", append(args, "-fps_mode:v", "vfr", "-c:v", "libx264",
					"-preset", "ultrafast", "-g", "25", "-sc_threshold", "0", "-c:a", "aac", filepath.Join(dir, name))...)
				return name
			}, Config{DisableHardware: true})
			info, err := b.Inspect(t.Context(), b.src)
			must(t, err)
			start, _ := millis(info.Video.StartTime)
			if info.DurationMs != 5000 || name == "delayed.mp4" && start-info.StartMs != 640 || name == "vfr.mp4" && !info.VFR {
				t.Fatalf("unexpected fixture %+v", info)
			}
			for _, target := range []int64{0, 1250, 2000} {
				for _, delivery := range []Delivery{FMP4(), HLS()} {
					req := request(b.src, target)
					req.Delivery = delivery
					c := captureStream(t, b, req)
					tracks := measure(t, c.data, c.ext).Streams
					video, vOK := millis(tracks[0].StartTime)
					audio, aOK := millis(tracks[1].StartTime)
					if !vOK || !aOK {
						t.Fatal("missing track PTS")
					}
					if c.ext == "ts" {
						video -= 1000
						audio -= 1000
					}
					want := max(0, start-info.StartMs-target)
					if target == 0 || info.VFR {
						closeMS(t, video, want, 1)
					} else {
						closeMS(t, video, want, 40)
					}
					closeMS(t, audio, 0, 30)
					t.Logf("%s target=%d first video/audio=%d/%d ms, EOS=%d", c.ext, target, video, audio, c.timeline.WindowEnd)
				}
			}
		})
	}
}

func TestHeldVFRPicture(t *testing.T) {
	b := newBench(t, func(t *testing.T, dir string) string {
		// Frame 24 is white for 960..1960 ms. Every other frame is black.
		tool(t, "ffmpeg", "-f", "lavfi", "-i", "color=black:size=320x180:rate=25:duration=5",
			"-f", "lavfi", "-i", "sine=frequency=440:sample_rate=48000:duration=5",
			"-vf", "drawbox=c=white:t=fill:enable='eq(n,24)',select='not(between(n,25,48))'",
			"-fps_mode:v", "vfr", "-c:v", "libx264", "-preset", "ultrafast", "-g", "25",
			"-sc_threshold", "0", "-c:a", "aac", filepath.Join(dir, "held.mp4"))
		return "held.mp4"
	}, Config{DisableHardware: true})
	for _, delivery := range []Delivery{FMP4(), HLS()} {
		t.Run(delivery.Format, func(t *testing.T) {
			req := request(b.src, 1250)
			req.Delivery = delivery
			c := captureStream(t, b, req)
			path := filepath.Join(t.TempDir(), "held."+c.ext)
			must(t, os.WriteFile(path, c.data, 0600))
			pixels := tool(t, "ffmpeg", "-i", path, "-an", "-vf", "scale=1:1,format=gray", "-frames:v", "2",
				"-fps_mode", "passthrough", "-f", "rawvideo", "pipe:1")
			result := measure(t, c.data, c.ext)
			var pts []int64
			for _, packet := range result.Packets {
				if packet.Index != 0 {
					continue
				}
				ms, ok := millis(packet.PTS)
				if !ok {
					t.Fatal("missing video PTS")
				}
				if c.ext == "ts" {
					ms -= 1000
				}
				pts = append(pts, ms)
				if len(pts) == 2 {
					break
				}
			}
			if len(pixels) != 2 || pixels[0] < 245 || pixels[1] > 10 || len(pts) != 2 {
				t.Fatalf("held frame lost: grayscale=%v, PTS=%v", pixels, pts)
			}
			closeMS(t, pts[0], 0, 1)
			closeMS(t, pts[1], 710, 1)
			t.Logf("target=1250 ms, decoded grayscale=%v at PTS=%v ms, EOS=%d ms", pixels, pts, c.timeline.WindowEnd)
		})
	}
}

func TestFirstFrameAfterInputSeek(t *testing.T) {
	s := session{inputStart: 1000, req: StartPlayback{Target: 3000}, info: Info{StartMs: 30000, Video: Track{StartTime: "33.640", Rate: "25/1"}}}
	if !s.validFirst(640) || s.validFirst(1161) {
		t.Fatal("lost distinction between source offset and missed GOP")
	}
	s.inputStart = 0
	if !s.validFirst(1161) || s.validFirst(-1) {
		t.Fatal("full decode rejected a valid audio lead or accepted a negative timestamp")
	}
	s.encoder = "copy"
	if !s.validFirst(0) || s.validFirst(640) {
		t.Fatal("copy requires exact alignment")
	}
}

func TestAudioTail(t *testing.T) {
	b := newBench(t, shortMovie("mp4", false, 3, 5), Config{DisableHardware: true})
	for _, delivery := range []Delivery{FMP4(), HLS()} {
		for _, target := range []int64{0, 4100} {
			req := request(b.src, target)
			req.Delivery = delivery
			if target == 0 {
				req.Mode = "audio_only"
				req.Quality = "original"
			}
			c := captureStream(t, b, req)
			if mode, err := b.Mode("player", c.id); err != nil || mode != req.Mode {
				t.Fatalf("tail mode %s, expected %s", mode, req.Mode)
			}
			if c.timeline.Duration != 5000 {
				t.Fatal(c.timeline)
			}
			checkAV(t, c)
			_, err := b.Position("player", c.id, 4100)
			must(t, err)
			tracks := measure(t, c.data, c.ext).Streams
			audio, ok := millis(tracks[1].Duration)
			if !ok || audio < 5000-target-30 {
				t.Fatalf("missing audio tail: %d", audio)
			}
		}
	}
}

func TestOffsetEOS(t *testing.T) {
	for _, ext := range []string{"mp4", "mkv"} {
		b := newBench(t, shortMovie(ext, true, 4, 4), Config{DisableHardware: true})
		for _, delivery := range []Delivery{FMP4(), HLS()} {
			req := request(b.src, 0)
			req.Delivery = delivery
			c := captureStream(t, b, req)
			closeMS(t, c.timeline.Duration, 4000, 50)
			checkAV(t, c)
		}
	}
}

func TestMidCueBitmapSeek(t *testing.T) {
	b := newBench(t, bitmapFixture, Config{DisableHardware: true})
	for _, ms := range []int64{2000, 2150, 2500} {
		for _, delivery := range []Delivery{FMP4(), HLS()} {
			req := request(b.src, ms)
			req.Delivery = delivery
			req.Mode, req.Quality, req.SubtitleTrack = "audio_only", "original", "2"
			c := captureStream(t, b, req)
			path := filepath.Join(t.TempDir(), "midcue."+c.ext)
			must(t, os.WriteFile(path, c.data, 0600))
			pixels := tool(t, "ffmpeg", "-i", path, "-vf", "select='eq(n,1)+eq(n,8)+eq(n,40)',crop=32:8:122:122,scale=1:1,format=gray", "-an", "-fps_mode", "passthrough", "-f", "rawvideo", "pipe:1")
			if len(pixels) != 3 || pixels[0] < 245 || pixels[1] < 245 || pixels[2] > 10 {
				t.Fatalf("at %d ms, lost cue: %v", ms, pixels)
			}
			t.Logf("%s seek=%d ms, frames 1/8/40 grayscale=%v", c.ext, ms, pixels)
		}
	}
}
