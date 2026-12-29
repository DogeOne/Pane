package remotedesktop

import (
	"context"
	"fmt"
	"io"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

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

const startupBudget = 20 * time.Second

type captureSource int

const (
	direct captureSource = iota
	gpuScale
	readback
	gdi
)

type candidate struct {
	encoder string
	source  captureSource
}

type captureKey struct {
	tool string
	spec CaptureSpec // includes adapter-0 output, display identity and dimensions
}

type verifiedCapture struct {
	candidate candidate
	until     time.Time
}

type WindowsCapture struct {
	Engine   *media.Engine
	mu       sync.Mutex
	verified map[captureKey]verifiedCapture
}

func (c *WindowsCapture) Available() bool { return c.Engine.FFmpegAvailable() }
func (c *WindowsCapture) Invalidate() {
	c.mu.Lock()
	defer c.mu.Unlock()
	clear(c.verified)
}

// Prefer a recently verified GPU on this output only. Keep software last so
// a temporarily unavailable driver is retried on the next session.
func (c *WindowsCapture) preferVerified(key captureKey, options []candidate) {
	c.mu.Lock()
	defer c.mu.Unlock()
	cached, ok := c.verified[key]
	if !ok || time.Now().After(cached.until) {
		return
	}
	if i := slices.Index(options, cached.candidate); i > 0 {
		copy(options[1:i+1], options[:i])
		options[0] = cached.candidate
	}
}

func (c *WindowsCapture) remember(key captureKey, opt candidate) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if opt.encoder == "" {
		delete(c.verified, key)
		return
	}
	if c.verified == nil || len(c.verified) >= 16 {
		c.verified = make(map[captureKey]verifiedCapture)
	}
	c.verified[key] = verifiedCapture{opt, time.Now().Add(5 * time.Minute)}
}

type ffmpegRun func(context.Context, []string, func(io.Reader) error) error

func videoRunner(engine *media.Engine) ffmpegRun {
	return func(ctx context.Context, args []string, consume func(io.Reader) error) error {
		return engine.RunFFmpeg(ctx, args, consume)
	}
}

func listed(ctx context.Context, run ffmpegRun, option string) []string {
	ctx, cancel := context.WithTimeout(ctx, time.Second)
	defer cancel()
	var data []byte
	err := run(ctx, []string{"-hide_banner", option}, func(r io.Reader) error {
		var err error
		data, err = io.ReadAll(io.LimitReader(r, 1<<20))
		return err
	})
	if err != nil {
		return nil
	}
	return strings.Fields(string(data))
}

var encoderOrder = []string{"h264_nvenc", "h264_qsv", "h264_amf", "libx264"}

func candidates(s CaptureSpec, encoders, filters []string) []candidate {
	dxgi := s.Monitor.hasDXGI && slices.Contains(filters, "ddagrab")
	scale := slices.Contains(filters, "scale_d3d11")
	var result []candidate
	for _, enc := range encoderOrder {
		if enc != "libx264" && !slices.Contains(encoders, enc) {
			continue
		}
		if dxgi {
			if enc == "h264_nvenc" && s.Width == s.Monitor.Width && s.Height == s.Monitor.Height {
				result = append(result, candidate{enc, direct})
			} else if scale && enc != "libx264" && (enc != "h264_qsv" || slices.Contains(filters, "hwdownload")) {
				result = append(result, candidate{enc, gpuScale})
			}
			if slices.Contains(filters, "hwdownload") {
				result = append(result, candidate{enc, readback})
			}
		}
		result = append(result, candidate{enc, gdi})
	}
	return result
}

func (c candidate) sourceArgs(s CaptureSpec) []string {
	m := s.Monitor
	format := "yuv420p"
	if c.encoder == "h264_qsv" {
		format = "nv12"
	}
	scale := fmt.Sprintf("scale=%d:%d:flags=fast_bilinear,format=%s", s.Width, s.Height, format)
	if c.source == gdi {
		return []string{"-f", "gdigrab", "-framerate", strconv.Itoa(s.FPS), "-offset_x", strconv.Itoa(m.X), "-offset_y", strconv.Itoa(m.Y),
			"-video_size", fmt.Sprintf("%dx%d", m.Width, m.Height), "-draw_mouse", "1", "-i", "desktop", "-vf", scale}
	}
	graph := fmt.Sprintf("ddagrab=output_idx=%d:framerate=%d:draw_mouse=1", m.dxgiIdx, s.FPS)
	switch c.source {
	case gpuScale:
		graph += fmt.Sprintf(",scale_d3d11=%d:%d:format=nv12", s.Width, s.Height)
		// QSV accepts NV12 or QSV surfaces. Download only the scaled NV12.
		if c.encoder == "h264_qsv" {
			graph += ",hwdownload,format=nv12"
		}
	case readback:
		graph += ",hwdownload,format=bgra," + scale
	}
	return []string{"-filter_complex", graph}
}

func encoderArgs(s CaptureSpec, encoder string) []string {
	rate := strconv.Itoa(s.BitrateKbps) + "k"
	args := []string{"-c:v", encoder}
	profile := "baseline"
	switch encoder {
	case "h264_nvenc":
		args = append(args, "-preset", "p1", "-tune", "ull", "-zerolatency", "1", "-rc", "cbr", "-forced-idr", "1")
	case "h264_qsv":
		args = append(args, "-async_depth", "1", "-pix_fmt", "nv12")
	case "h264_amf":
		args = append(args, "-usage", "ultralowlatency", "-quality", "speed")
		profile = "constrained_baseline"
	case "libx264":
		args = append(args, "-preset", "ultrafast", "-tune", "zerolatency", "-pix_fmt", "yuv420p", "-x264-params", "repeat-headers=1:scenecut=0")
	}
	return append(args, "-b:v", rate, "-maxrate", rate, "-bufsize", strconv.Itoa(s.BitrateKbps/2)+"k",
		"-bf", "0", "-g", strconv.Itoa(s.FPS*2), "-profile:v", profile, "-flush_packets", "1", "-f", "h264", "pipe:1")
}

// SplitAnnexB only marks a type-5 picture after prepending its SPS and PPS.
func decodePictures(r io.Reader, emit func(Frame) error) error {
	first := true
	return SplitAnnexB(r, func(f Frame) error {
		if first && f.Flags&FlagKeyframe == 0 {
			return errFrame
		}
		first = false
		return emit(f)
	})
}

func (c *WindowsCapture) Capture(ctx context.Context, s CaptureSpec, emit func(string, Frame) error) error {
	deadline := time.Now().Add(startupBudget - time.Second) // allow job teardown
	tool, err := c.Engine.ToolIdentity("ffmpeg")
	if err != nil {
		return media.ErrTool
	}
	run := videoRunner(c.Engine)
	encoders := listed(ctx, run, "-encoders")
	var filters []string
	if s.Monitor.hasDXGI {
		filters = listed(ctx, run, "-filters")
	}
	return c.captureWith(ctx, s, tool, candidates(s, encoders, filters), deadline, run, emit)
}

func (c *WindowsCapture) captureWith(ctx context.Context, s CaptureSpec, tool string, options []candidate, deadline time.Time,
	run ffmpegRun, emit func(string, Frame) error) error {
	key := captureKey{tool, s}
	c.preferVerified(key, options)
	for i, opt := range options {
		if ctx.Err() != nil {
			return ctx.Err()
		}
		// Divide remaining startup time across untried candidates. Even if
		// every GPU stalls, software still gets a full share for each source.
		budget := min(3*time.Second, time.Until(deadline)/time.Duration(len(options)-i))
		if budget <= 0 {
			break
		}
		args := append([]string{"-hide_banner", "-nostdin", "-v", "error"}, opt.sourceArgs(s)...)
		args = append(args, encoderArgs(s, opt.encoder)...)
		attempt, cancel := context.WithCancel(ctx)
		timer := time.AfterFunc(budget, cancel)
		sent := false
		err := run(attempt, args, func(r io.Reader) error {
			return decodePictures(r, func(f Frame) error {
				if !sent {
					if !timer.Stop() || attempt.Err() != nil {
						return context.Canceled
					}
					sent = true
					if opt.encoder != "libx264" {
						c.remember(key, opt)
					}
				}
				return emit(opt.encoder, f)
			})
		})
		timer.Stop()
		cancel()
		if ctx.Err() == nil && (!sent || err != nil) {
			c.remember(key, candidate{})
		}
		// A decoder may already be attached. Never switch after publishing.
		if sent {
			return err
		}
	}
	if ctx.Err() != nil {
		return ctx.Err()
	}
	return media.ErrTool
}

// ProbeRemoteEncoders exercises the exact baseline encoder options without
// accessing the interactive desktop. A listing alone cannot verify a driver.
func ProbeRemoteEncoders(ctx context.Context, engine *media.Engine) []string {
	run := videoRunner(engine)
	encoders := listed(ctx, run, "-encoders")
	var verified []string
	for _, enc := range encoderOrder {
		if ctx.Err() != nil {
			break
		}
		if enc != "libx264" && !slices.Contains(encoders, enc) {
			continue
		}
		args := []string{"-nostdin", "-v", "error", "-f", "lavfi", "-i", "color=size=320x180:rate=30", "-frames:v", "3"}
		args = append(args, encoderArgs(CaptureSpec{FPS: 30, BitrateKbps: 1000}, enc)...)
		probe, cancel := context.WithTimeout(ctx, 2*time.Second)
		key := false
		err := run(probe, args, func(r io.Reader) error {
			return decodePictures(r, func(Frame) error { key = true; return nil })
		})
		cancel()
		if err == nil && key {
			verified = append(verified, enc)
		}
	}
	return verified
}
