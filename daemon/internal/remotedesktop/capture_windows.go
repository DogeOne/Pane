package remotedesktop

import (
	"context"
	"fmt"
	"io"
	"strconv"

	"pane/daemon/internal/media"
)

type CaptureSpec struct {
	Monitor                         Monitor
	Width, Height, FPS, BitrateKbps int
}

type ScreenCapturer interface {
	Available() bool
	Capture(context.Context, CaptureSpec, func(string, Frame) error) error
}

type WindowsCapture struct{ Engine *media.Engine }

func (c WindowsCapture) Available() bool { return c.Engine.FFmpegAvailable() }

func sourceArgs(s CaptureSpec, gdi bool) []string {
	m := s.Monitor
	scale := fmt.Sprintf("scale=%d:%d:flags=fast_bilinear,format=yuv420p", s.Width, s.Height)
	if !gdi {
		graph := fmt.Sprintf("ddagrab=output_idx=%d:framerate=%d:draw_mouse=1,hwdownload,format=bgra,%s", m.dxgiIdx, s.FPS, scale)
		return []string{"-f", "lavfi", "-i", graph}
	}
	return []string{"-f", "gdigrab", "-framerate", strconv.Itoa(s.FPS), "-offset_x", strconv.Itoa(m.X), "-offset_y", strconv.Itoa(m.Y),
		"-video_size", fmt.Sprintf("%dx%d", m.Width, m.Height), "-draw_mouse", "1", "-i", "desktop", "-vf", scale}
}

func encoderArgs(s CaptureSpec, encoder string) []string {
	rate := strconv.Itoa(s.BitrateKbps) + "k"
	args := []string{"-c:v", encoder}
	if encoder == "h264_nvenc" {
		args = append(args, "-preset", "p1", "-tune", "ull", "-zerolatency", "1", "-rc", "cbr", "-forced-idr", "1")
	} else {
		args = append(args, "-preset", "ultrafast", "-tune", "zerolatency", "-pix_fmt", "yuv420p", "-x264-params", "repeat-headers=1:scenecut=0")
	}
	return append(args, "-b:v", rate, "-maxrate", rate, "-bufsize", strconv.Itoa(s.BitrateKbps/2)+"k",
		"-bf", "0", "-g", strconv.Itoa(s.FPS*2), "-profile:v", "baseline", "-flush_packets", "1", "-f", "h264", "pipe:1")
}

func (c WindowsCapture) Capture(ctx context.Context, s CaptureSpec, emit func(string, Frame) error) error {
	hardware, err := c.Engine.ProbeEncoders(ctx)
	encoders := []string{"libx264"}
	if err == nil && hardware.H264.Usable {
		encoders = []string{"h264_nvenc", "libx264"}
	}
	return captureWith(ctx, s, encoders, c.Engine.RunFFmpeg, emit)
}

func captureWith(ctx context.Context, s CaptureSpec, encoders []string,
	run func(context.Context, []string, func(io.Reader) error) error, emit func(string, Frame) error) error {
	sources := []bool{true}
	if s.Monitor.hasDXGI {
		sources = []bool{false, true}
	}
	for _, encoder := range encoders {
		for _, gdi := range sources {
			if ctx.Err() != nil {
				return ctx.Err()
			}
			args := append([]string{"-hide_banner", "-nostdin", "-v", "error"}, sourceArgs(s, gdi)...)
			args = append(args, encoderArgs(s, encoder)...)
			sent := false
			err := run(ctx, args, func(r io.Reader) error {
				return SplitAnnexB(r, func(f Frame) error {
					if !sent && f.Flags&FlagKeyframe == 0 {
						return errFrame
					}
					sent = true
					return emit(encoder, f)
				})
			})
			// Once a decoder is attached, never silently switch its source or codec.
			if sent {
				return err
			}
		}
	}
	return media.ErrTool
}
