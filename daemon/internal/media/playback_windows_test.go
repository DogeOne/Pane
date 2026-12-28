package media

import (
	"bytes"
	"encoding/binary"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"testing"
	"time"

	"pane/daemon/internal/scheduler"
)

func TestProbeTracksPreserveStreamMetadata(t *testing.T) {
	info := Info{Streams: []Track{
		{Index: 0, Type: "video", Codec: "h264", Width: 1920, Height: 1080},
		{Index: 1, Type: "audio", Codec: "aac"},
		{Index: 2, Type: "subtitle", Codec: "ass"},
		{Index: 3, Type: "subtitle", Codec: "dvd_subtitle"},
		{Index: 4, Type: "subtitle", Codec: "unknown"},
	}}
	info.Streams[1].Tags.Language = "eng"
	for i, track := range info.ProbeTracks() {
		if track.Track != info.Streams[i] || track.Language != info.Streams[i].Tags.Language ||
			track.Kind != []string{"", "", "text", "bitmap", ""}[i] {
			t.Fatalf("unexpected probe metadata: %+v", track)
		}
	}
}

func TestProbe(t *testing.T) {
	b := newBench(t, fixture, Config{})
	info, err := b.Inspect(t.Context(), b.src)
	must(t, err)
	if info.Container != "matroska,webm" || info.StartMs != 30000 || info.DurationMs != 30000 || !info.VFR ||
		info.MaxGOPFrames < 120 || info.MaxGOPMs < 4400 || len(info.Streams) != 4 || info.Streams[1].Type != "audio" ||
		info.Streams[2].Type != "audio" || info.Streams[3].SubtitleKind() != "text" {
		t.Fatalf("probe: %+v", info)
	}
	t.Logf("MKV start=%d duration=%d VFR=%t GOP=%d frames (%d ms), keyframes=%v, 2 audio + %s",
		info.StartMs, info.DurationMs, info.VFR, info.MaxGOPFrames, info.MaxGOPMs, info.Keyframes, info.Streams[3].Codec)
	data, err := b.Text(t.Context(), b.src, "3")
	must(t, err)
	if !bytes.Contains(data, []byte("00:27.000 --> 00:28.500")) || !bytes.Contains(data, []byte("Near the end")) {
		t.Fatalf("subtitle %s", data)
	}
	if _, err = b.Text(t.Context(), b.src, "1"); err != ErrTrack {
		t.Fatal(err)
	}
}

func TestNVENC(t *testing.T) {
	e := New(nil, Config{})
	a := audit{root: t.TempDir()}
	a.watch(e)
	caps, err := e.ProbeEncoders(t.Context())
	must(t, err)
	for _, enc := range []Encoder{caps.H264, caps.HEVC} {
		if enc.Usable && !enc.Listed {
			t.Fatal(enc)
		}
		t.Logf("%s profile=%s listed=%t encoded=%t", enc.Name, enc.Profile, enc.Listed, enc.Usable)
	}
	a.check(t)
}

type streamProbe struct {
	Streams []Track
	Packets []struct {
		Index    int    `json:"stream_index"`
		PTS      string `json:"pts_time"`
		Duration string `json:"duration_time"`
		Flags    string `json:"flags"`
	}
}

func measure(t *testing.T, media []byte, ext string) streamProbe {
	t.Helper()
	name := filepath.Join(t.TempDir(), "capture."+ext)
	must(t, os.WriteFile(name, media, 0600))
	data := tool(t, "ffprobe", "-show_entries", "packet=stream_index,pts_time,duration_time,flags:stream=index,codec_name,codec_type,start_time,duration,width,height", "-of", "json", name)
	var result streamProbe
	must(t, json.Unmarshal(data, &result))
	if len(result.Streams) != 2 || result.Streams[0].Codec != "h264" || result.Streams[1].Codec != "aac" {
		t.Fatalf("output tracks: %+v", result.Streams)
	}
	return result
}

func closeMS(t *testing.T, got, want, delta int64) {
	t.Helper()
	if got < want-delta || got > want+delta {
		t.Fatalf("%d ms, expected %d ± %d", got, want, delta)
	}
}

// Count positive zero crossings in half a second of decoded mono PCM.
// The two generated tracks are 400 and 880 Hz respectively.
func selectedFrequency(t *testing.T, data []byte) int {
	t.Helper()
	path := filepath.Join(t.TempDir(), "audio.mp4")
	must(t, os.WriteFile(path, data, 0600))
	pcm := tool(t, "ffmpeg", "-i", path, "-ss", "0.1", "-t", "0.5", "-map", "0:a:0", "-ar", "48000", "-ac", "1", "-f", "s16le", "pipe:1")
	crossings := 0
	var prev int16
	for len(pcm) >= 2 {
		sample := int16(binary.LittleEndian.Uint16(pcm))
		if prev <= 0 && sample > 0 {
			crossings++
		}
		prev = sample
		pcm = pcm[2:]
	}
	return 2 * crossings
}

func TestDirectSeek(t *testing.T) {
	b := newBench(t, fixture, Config{})
	caps, err := b.engine.ProbeEncoders(t.Context())
	must(t, err)
	automatic := "libx264"
	if caps.H264.Usable {
		automatic = "h264_nvenc"
	}
	for _, tc := range []struct {
		name, mode, want string
		target           int64
		software         bool
	}{
		{"aligned", "audio_only", "copy", 27000, false},
		{"hardware", "transcode", automatic, 27152, false},
		{"software", "transcode", "libx264", 27201, true},
		{"preroll", "audio_only", "libx264", 27201, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			b.engine.config.DisableHardware = tc.software
			req := request(b.src, tc.target)
			req.AudioTrack = "2"
			req.SubtitleTrack = "3"
			req.Mode = tc.mode
			req.Quality = "original"
			init := call[FMP4Segment](t, b.Peer, req)
			s := b.lookup("player", init.SessionID)
			if s == nil || s.encoder != tc.want {
				t.Fatalf("expected active %s session", tc.want)
			}
			mode, err := b.Mode("player", init.SessionID)
			if err != nil || (mode == "audio_only") != (tc.want == "copy") {
				t.Fatalf("mode %q, %v", mode, err)
			}
			if init.Type != "init" || init.Sequence != 0 || init.Last ||
				init.Timeline != (Timeline{30000, tc.target, tc.target, tc.target, tc.target}) {
				t.Fatalf("init %+v", init.Timeline)
			}
			data := decode(t, init.Data)
			reader := bytes.NewReader(data)
			_, _, _, err = pair(reader, "ftyp", "moov")
			if err != nil || reader.Len() != 0 {
				t.Fatal("invalid init")
			}
			_, err = b.Handle(t.Context(), "player", message(t, "bad", FMP4Get{"fmp4_get", s.id, 2}))
			if err != ErrSequence {
				t.Fatalf("out of order: %v", err)
			}
			last := false
			var starts []int64
			var end int64
			for n := int64(1); n <= 10 && !last; n++ {
				chunk := call[FMP4Segment](t, b.Peer, FMP4Get{"fmp4_get", init.SessionID, n})
				if chunk.Sequence != n || chunk.SessionID != init.SessionID || chunk.Type != "media" || chunk.Timeline.WindowEnd <= end || chunk.Timeline.SegmentStart < tc.target {
					t.Fatal(chunk.Timeline)
				}
				fragment := decode(t, chunk.Data)
				reader = bytes.NewReader(fragment)
				_, _, _, err := pair(reader, "moof", "mdat")
				if err != nil || reader.Len() != 0 {
					t.Fatal("invalid media")
				}
				starts = append(starts, chunk.Timeline.SegmentStart)
				end = chunk.Timeline.WindowEnd
				data = append(data, fragment...)
				last = chunk.Last
			}
			if !last {
				t.Fatal("no EOS")
			}
			closeMS(t, end, 30000, 40)
			result := measure(t, data, "mp4")
			video, _ := millis(result.Streams[0].StartTime)
			audio, _ := millis(result.Streams[1].StartTime)
			duration, _ := millis(result.Streams[0].Duration)
			closeMS(t, video, audio, 40)
			closeMS(t, tc.target+video+duration, 30000, 40)
			key := 0
			for _, pkt := range result.Packets {
				if pkt.Index != 0 || len(pkt.Flags) == 0 || pkt.Flags[0] != 'K' {
					continue
				}
				pts, ok := millis(pkt.PTS)
				if !ok || key >= len(starts) {
					t.Fatal("missing fragment")
				}
				closeMS(t, starts[key], tc.target+pts, 1)
				key++
			}
			if key != len(starts) {
				t.Fatalf("keyframe count %d vs %d", key, len(starts))
			}
			freq := selectedFrequency(t, data)
			if freq < 875 || freq > 885 {
				t.Fatalf("wrong audio track, got %d Hz", freq)
			}
			_, err = b.Handle(t.Context(), "player", message(t, "extra", FMP4Get{"fmp4_get", init.SessionID, int64(len(starts) + 1)}))
			if !errors.Is(err, ErrSequence) {
				t.Fatal("accepted pull after EOS")
			}
			t.Logf("target=%d encoder=%s segments=%v video/audio start=%d/%d video duration=%d audio=%d Hz end=%d EOS=%t", tc.target, s.encoder, starts, video, audio, duration, freq, end, last)
		})
	}
}

func TestHLS(t *testing.T) {
	b := newBench(t, fixture, Config{DisableHardware: true})
	req := request(b.src, 152)
	req.Delivery = HLS()
	playlist := call[Playlist](t, b.Peer, req)
	if len(playlist.Segments) != 1 || playlist.Timeline.WindowEnd >= 3000 {
		t.Fatal(playlist)
	}
	if _, err := b.Handle(t.Context(), "player", message(t, "future", HLSGet{"hls_get", playlist.SessionID, "s99"})); err != ErrNotReady {
		t.Fatal(err)
	}
	deadline := time.Now().Add(4 * time.Second)
	var err error
	for len(playlist.Segments) < 3 && time.Now().Before(deadline) {
		time.Sleep(10 * time.Millisecond)
		playlist, err = b.Playlist("player", playlist.SessionID)
		must(t, err)
	}
	if len(playlist.Segments) < 3 || len(playlist.Segments) >= 29 {
		t.Fatalf("unexpected ready count %d", len(playlist.Segments))
	}
	_, err = scheduler.Encode(message(t, "playlist", playlist))
	must(t, err)
	for _, part := range playlist.Segments {
		if !part.Ready {
			t.Fatal("not ready")
		}
		resp := call[HLSSegment](t, b.Peer, HLSGet{"hls_get", playlist.SessionID, part.SegmentID})
		result := measure(t, decode(t, resp.Data), "ts")
		pts, _ := millis(result.Streams[0].StartTime)
		duration, _ := millis(result.Streams[0].Duration)
		closeMS(t, req.Target+pts-1000, part.Start, 1)
		closeMS(t, duration, part.Duration, 35)
	}
	inside, err := b.Seek(t.Context(), "player", playlist.SessionID, "inside", 750)
	must(t, err)
	if pos := inside.(Position); pos.SessionID != playlist.SessionID || pos.Timeline.Position != 750 {
		t.Fatal(pos)
	}
	_, err = scheduler.Encode(message(t, "position", inside))
	must(t, err)
	if _, err := b.Seek(t.Context(), "player", playlist.SessionID, "badTarget", 30001); err != ErrTarget {
		t.Fatal(err)
	}
	// A second seek can arrive against the last published ID while its
	// replacement is still being prepared.
	superseded := make(chan error, 1)
	go func() {
		_, err := b.Seek(t.Context(), "player", playlist.SessionID, "drag", 19000)
		superseded <- err
	}()
	waitUntil(t, func() bool {
		b.mu.Lock()
		defer b.mu.Unlock()
		s := b.sessions["player"]
		return s != nil && s.requestID == "drag"
	})
	next, err := b.Seek(t.Context(), "player", playlist.SessionID, "outside", 27000)
	must(t, err)
	if err := <-superseded; !errors.Is(err, ErrClosed) {
		t.Fatal("intermediate seek was not discarded")
	}
	rebuilt := next.(Playlist)
	if rebuilt.SessionID == playlist.SessionID || len(rebuilt.Segments) != 1 || rebuilt.Timeline.WindowStart != 27000 {
		t.Fatal(rebuilt)
	}
	_, err = b.Handle(t.Context(), "player", message(t, "stale", HLSGet{"hls_get", playlist.SessionID, "s0"}))
	if !errors.Is(err, ErrClosed) {
		t.Fatal(err)
	}
	t.Logf("initial ready=1, %d immediate downloads through %d ms, rebuilt at %d ms", len(playlist.Segments), playlist.Timeline.WindowEnd, rebuilt.Timeline.WindowStart)
	b.Stop("player")
	if _, err = b.Playlist("player", rebuilt.SessionID); err != ErrClosed {
		t.Fatal(err)
	}
}

func TestCopyAndSubtitlePolicy(t *testing.T) {
	info := Info{Video: Track{Type: "video", Codec: "h264", PixelFormat: "yuv420p"}, Bitrate: 1_000_000, MaxGOPMs: 4000}
	req := request(Source{}, 27000)
	req.Mode = "audio_only"
	req.Quality = "original"
	client := Client{H264: true, MaxBitrate: 5_000_000}
	if !canCopy(req, client, info, false) || canCopy(req, Client{H264: true}, info, false) ||
		canCopy(req, Client{MaxBitrate: 5000000}, info, false) {
		t.Fatal("codec or bandwidth")
	}
	req.Quality = "720p"
	if canCopy(req, client, info, false) {
		t.Fatal("scaling")
	}
	for _, codec := range []string{"subrip", "srt", "webvtt", "ass", "ssa", "mov_text"} {
		if (Track{Type: "subtitle", Codec: codec}).SubtitleKind() != "text" {
			t.Fatal(codec)
		}
	}
	for _, codec := range []string{"hdmv_pgs_subtitle", "dvd_subtitle", "dvb_subtitle"} {
		info.Streams = []Track{{Type: "subtitle", Codec: codec, Index: 8}}
		req.Quality = "original"
		req.SubtitleTrack = "8"
		tracks, err := selectTracks(info, req)
		must(t, err)
		if tracks.bitmap.SubtitleKind() != "bitmap" || canCopy(req, client, info, tracks.bitmap.Type != "") {
			t.Fatal(codec)
		}
		args := encodeArgs(req, tracks, "libx264")
		if args[0] != "-filter_complex" || !bytes.Contains([]byte(args[1]), []byte("[0:8]overlay")) {
			t.Fatal(args)
		}
	}
}
