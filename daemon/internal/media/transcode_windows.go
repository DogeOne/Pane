package media

import (
	"context"
	"fmt"
	"strconv"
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
	src, err := p.pin(s.ctx, s.req.Source)
	if err != nil {
		return err
	}
	s.src = src
	stop := context.AfterFunc(src.ctx, func() { s.cancel(context.Cause(src.ctx)) })
	context.AfterFunc(s.ctx, func() { stop() })

	info, err := e.inspect(s.ctx, src)
	if err != nil {
		return err
	}
	if s.req.Target >= info.DurationMs {
		return ErrTarget
	}
	if s.sourceDuration == 0 {
		s.sourceDuration = info.DurationMs
	}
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

func (s *session) encode(t selection, encoder string) error {
	s.encoder = encoder
	before := []string{"-nostdin", "-ss", seconds(s.req.Target)}
	after := encodeArgs(s.req, t, encoder)
	if s.req.Delivery.Format == "hls" {
		return s.hls(before, after)
	}
	// Video first (track 1), one trun per track, fixed timescales, no B
	// frames. delay_moov represents encoder priming and fractional seeks.
	after = append(after, "-movflags", "+delay_moov+default_base_moof+frag_keyframe+skip_trailer",
		"-movie_timescale", "1000", "-video_track_timescale", "90000", "-f", "mp4", "pipe:1")
	return s.peer.engine.input(s.ctx, s.src, "ffmpeg", before, after, s.readMP4)
}

func encodeArgs(req StartPlayback, t selection, encoder string) []string {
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
