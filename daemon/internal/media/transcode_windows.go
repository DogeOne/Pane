package media

import (
	"context"
	"fmt"
	"math"
	"strconv"
	"strings"
)

func validQuality(q string) bool {
	switch q {
	case "original", "auto", "1080p", "720p", "480p":
		return true
	}
	return false
}

func canCopy(req StartPlayback, c Client, i Info, burn bool) bool {
	v := i.Video
	compatible := c.H264 && v.Codec == "h264" || c.HEVC && v.Codec == "hevc"
	return req.Mode == "audio_only" && (req.Quality == "original" || req.Quality == "auto") &&
		!burn && compatible && v.PixelFormat == "yuv420p" && v.BFrames == 0 &&
		i.Bitrate > 0 && c.MaxBitrate >= i.Bitrate+160000 &&
		i.MaxGOPMs > 0 && float64(i.Bitrate)*float64(i.MaxGOPMs)/8000 < maxPayload*0.8
}

type selection struct {
	video, audio, bitmap Track
}

func selectTracks(i Info, req StartPlayback) (selection, error) {
	tracks := selection{video: i.Video}
	if req.AudioTrack != "none" {
		t, ok := i.find("audio", req.AudioTrack)
		if !ok {
			if req.AudioTrack != "default" {
				return tracks, ErrTrack
			}
		} else {
			tracks.audio = t
		}
	}
	if req.SubtitleTrack != "none" {
		t, ok := i.find("subtitle", req.SubtitleTrack)
		if !ok || t.SubtitleKind() == "" {
			return tracks, ErrTrack
		}
		if t.SubtitleKind() == "bitmap" {
			tracks.bitmap = t
		}
	}
	return tracks, nil
}

func (s *session) produce() error {
	p := s.peer
	e := p.engine
	src := s.src
	stop := context.AfterFunc(src.ctx, func() { s.cancel(context.Cause(src.ctx)) })
	context.AfterFunc(s.ctx, func() { stop() })
	info := s.info
	tracks, err := selectTracks(info, s.req)
	if err != nil {
		return err
	}
	target := s.req.Target
	s.timeline = Timeline{info.DurationMs, target, target, target, target}

	// No retry after a response has committed a stream's initialization,
	// track configuration or timestamp mapping to the client.
	if tracks.audio.Type != "" && canCopy(s.req, p.client, info, tracks.bitmap.Type != "") &&
		e.aligned(s.ctx, src, info, tracks.audio, target) {
		if err = s.encode(tracks, "copy"); err == nil || s.published.Load() || s.ctx.Err() != nil {
			return err
		}
	}
	if !e.config.DisableHardware {
		if caps, err := e.ProbeEncoders(s.ctx); err == nil && caps.H264.Usable {
			if err = s.encode(tracks, "h264_nvenc"); err == nil || s.published.Load() || s.ctx.Err() != nil {
				return err
			}
		}
	}
	return s.encode(tracks, "libx264")
}

func (s *session) frameMs() int64 {
	fps := rate(s.info.Video.Rate)
	if fps < 1 {
		return 40
	}
	return int64(math.Ceil(1000 / fps))
}

// A bad demuxer seek must be detected before committing the new stream.
func (s *session) validFirst(start int64) bool {
	if s.encoder == "copy" {
		return start == 0
	}
	// A full decode can legitimately have an audio lead. Only an input
	// seek can miss a prior GOP.
	if start < 0 {
		return false
	}
	videoStart, _ := millis(s.info.Video.StartTime)
	expected := max(0, videoStart-s.info.StartMs-s.req.Target)
	return s.inputStart == 0 || start <= expected+max(100, 2*s.frameMs())
}

func (s *session) encode(t selection, encoder string) error {
	s.encoder = encoder
	if encoder == "copy" {
		return s.attempt(t, s.req.Target, false)
	}
	// Seek early enough to decode a complete GOP before output trimming.
	// Without an index of active display sets bitmap rendering must start
	// at the beginning. A late or absent first picture retries from zero.
	early := max(0, s.req.Target-max(2000, 2*s.info.MaxGOPMs))
	if t.bitmap.Type != "" {
		early = 0
	}
	remaining := s.info.DurationMs - s.req.Target
	pad := remaining <= s.frameMs()
	if vdur, ok := millis(t.video.Duration); ok {
		begin, _ := millis(t.video.StartTime)
		videoEnd := begin - s.info.StartMs + vdur
		if t.audio.Type != "" && videoEnd < s.info.DurationMs-s.frameMs() {
			pad = true
			early = min(early, max(0, videoEnd-max(2000, 2*s.info.MaxGOPMs)))
		}
	}
	err := s.attempt(t, early, pad)
	if err == nil || s.published.Load() || s.ctx.Err() != nil {
		return err
	}
	if early > 0 || !pad {
		// A missing video duration (common in MKV) can conceal an audio
		// tail. Decode the final picture and hold it during remaining audio.
		return s.attempt(t, 0, true)
	}
	return err
}

func (s *session) attempt(t selection, early int64, pad bool) error {
	s.inputStart = early
	before := []string{"-nostdin"}
	if early > 0 {
		before = append(before, "-ss", seconds(early))
	}
	trim := s.req.Target - early
	var after []string
	if trim > 0 {
		after = append(after, "-ss", seconds(trim))
	}
	if s.req.Delivery.Format == "hls" {
		before = append(before, "-readrate", "1.5", "-readrate_initial_burst", seconds(trim+4000))
	}
	var filters []string
	remaining := s.info.DurationMs - s.req.Target
	if t.audio.Type != "" {
		// An input end edit can discard up to one AAC access unit. Flush
		// that unit through the encoder, with an output stop time so it
		// cannot extend playback beyond the normalized source duration.
		after = append(after, "-af", "aresample=48000,apad=pad_len=1024")
	}
	if pad {
		filters = append(filters, "tpad=stop_mode=clone:stop_duration="+seconds(s.info.DurationMs))
		if remaining <= s.frameMs() && !s.info.VFR {
			// The final visible picture may straddle the requested time.
			// Align the held frame with the requested sub-frame remainder.
			filters = append(filters, "trim=start="+seconds(trim), "setpts=PTS-STARTPTS+ceil("+seconds(trim)+"/TB)")
		}
	}
	if s.info.VFR && trim > 0 {
		filters = append(filters, heldPicture(trim))
	}
	after = append(after, "-t", seconds(max(remaining, s.frameMs())))
	after = append(after, encodeArgs(s.req, t, s.encoder, filters...)...)
	if s.req.Delivery.Format == "hls" {
		return s.hls(before, after)
	}
	// Video first (track 1), one trun per track, fixed timescales, no B
	// frames. delay_moov represents encoder priming and fractional seeks.
	after = append(after, "-movflags", "+delay_moov+default_base_moof+frag_keyframe+skip_trailer",
		"-movie_timescale", "1000", "-video_track_timescale", "90000", "-f", "mp4", "pipe:1")
	return s.peer.engine.input(s.ctx, s.src, "ffmpeg", before, after, s.readMP4)
}

// Shift the cut to zero in microseconds. The fps branch samples just tick
// zero, holding the last picture at or before the cut. Rounding up keeps
// every later picture off that tick, even when there is no earlier one.
// Interleave the untouched later timestamps and restore the output -ss clock.
func heldPicture(trim int64) string {
	return fmt.Sprintf("settb=AVTB,setpts=PTS-%[1]d,split[atcut][rest];"+
		"[atcut]fps=25:round=up,trim=start_pts=0:end_pts=1[held];"+
		"[rest]trim=start_pts=1[later];"+
		"[held][later]interleave,setpts=PTS+%[1]d", trim*1000)
}

func encodeArgs(req StartPlayback, t selection, encoder string, filters ...string) []string {
	width, height, kbps := 1920, 1080, 5000
	switch req.Quality {
	case "720p":
		width, height, kbps = 1280, 720, 2600
	case "480p":
		width, height, kbps = 854, 480, 1200
	case "original":
		width, height, kbps = t.video.Width, t.video.Height, 6500
	}
	scale := fmt.Sprintf("scale=w='min(%d,iw)':h='min(%d,ih)':force_original_aspect_ratio=decrease:force_divisible_by=2", width, height)
	if len(filters) > 0 {
		scale += "," + strings.Join(filters, ",")
	}
	var args []string
	if t.bitmap.Type != "" {
		graph := "[0:" + t.video.ID() + "][0:" + t.bitmap.ID() + "]overlay=eof_action=pass:repeatlast=0,format=yuv420p," + scale + "[v]"
		args = append(args, "-filter_complex", graph, "-map", "[v]")
	} else {
		args = append(args, "-map", "0:"+t.video.ID())
		if encoder != "copy" {
			args = append(args, "-vf", scale)
		}
	}
	if t.audio.Type != "" {
		args = append(args, "-map", "0:"+t.audio.ID(), "-c:a", "aac", "-b:a", "128k", "-ac", "2", "-ar", "48000")
	}
	args = append(args, "-map_metadata", "-1", "-map_chapters", "-1", "-sn", "-dn", "-c:v", encoder)
	if encoder == "copy" {
		return args
	}
	if encoder == "h264_nvenc" {
		args = append(args, "-preset", "p4", "-tune", "ll", "-forced-idr", "1", "-profile:v", "high")
	} else {
		args = append(args, "-preset", "veryfast", "-tune", "zerolatency", "-sc_threshold", "0")
	}
	bitrate := strconv.Itoa(kbps) + "k"
	return append(args, "-pix_fmt", "yuv420p", "-b:v", bitrate, "-maxrate", bitrate, "-bufsize", strconv.Itoa(2*kbps)+"k",
		"-bf", "0", "-fps_mode:v", "passthrough", "-enc_time_base:v", "demux", "-force_key_frames", "expr:gte(t,n_forced*1)")
}
