package remotedesktop

import (
	"bytes"
	"context"
	"errors"
	"io"
	"slices"
	"strings"
	"testing"
	"time"

	"pane/daemon/internal/media"
)

func TestCaptureFallback(t *testing.T) {
	spec := CaptureSpec{Monitor: Monitor{Index: 1, hasDXGI: true, dxgiIdx: 0, X: -1920, Y: 6, Width: 1920, Height: 1080}, Width: 1280, Height: 720, FPS: 30, BitrateKbps: 4000}
	var commands []string
	run := func(ctx context.Context, args []string, consume func(io.Reader) error) error {
		commands = append(commands, strings.Join(args, " "))
		if len(commands) < 4 {
			return errors.New("no hardware")
		}
		return consume(bytes.NewReader(bytes.Join([][]byte{nal(7, 1), nal(8, 1), nal(5, 0x80)}, nil)))
	}
	var selected string
	err := new(WindowsCapture).captureWith(t.Context(), spec, "tool", candidates(spec, []string{"h264_nvenc"}, []string{"ddagrab", "hwdownload"}), time.Now().Add(startupBudget), run, func(enc string, _ Frame) error { selected = enc; return nil })
	if err != nil || len(commands) != 4 || selected != "libx264" {
		t.Fatal(commands, err)
	}
	for i, fragment := range []string{
		"ddagrab=output_idx=0:framerate=30:draw_mouse=1,hwdownload,format=bgra,scale=1280:720:flags=fast_bilinear,format=yuv420p",
		"-f gdigrab -framerate 30 -offset_x -1920 -offset_y 6 -video_size 1920x1080 -draw_mouse 1 -i desktop",
		"libx264 -preset ultrafast -tune zerolatency",
		"repeat-headers=1:scenecut=0",
	} {
		if !strings.Contains(commands[i], fragment) || !strings.Contains(commands[i], "-b:v 4000k -maxrate 4000k -bufsize 2000k -bf 0 -g 60") {
			t.Fatal(commands[i])
		}
	}
	if !strings.Contains(commands[0], "h264_nvenc -preset p1 -tune ull -zerolatency 1") ||
		!strings.Contains(commands[2], "ddagrab=output_idx=0:") || !strings.Contains(commands[3], "-f gdigrab") {
		t.Fatal(commands)
	}
}

func TestCaptureWithoutAdapter0Output(t *testing.T) {
	spec := CaptureSpec{Monitor: Monitor{Index: 0, X: -1920, Y: 0, Width: 1920, Height: 1080}, Width: 1280, Height: 720, FPS: 30, BitrateKbps: 4000}
	var calls int
	run := func(_ context.Context, args []string, consume func(io.Reader) error) error {
		calls++
		cmd := strings.Join(args, " ")
		if strings.Contains(cmd, "ddagrab") || !strings.Contains(cmd, "-f gdigrab -framerate 30 -offset_x -1920 -offset_y 0 -video_size 1920x1080 -draw_mouse 1 -i desktop") {
			t.Fatal(cmd)
		}
		if calls == 1 {
			return errors.New("no hardware encoder")
		}
		return consume(bytes.NewReader(bytes.Join([][]byte{nal(7, 1), nal(8, 1), nal(5, 0x80)}, nil)))
	}
	var selected string
	err := new(WindowsCapture).captureWith(t.Context(), spec, "tool", candidates(spec, []string{"h264_nvenc"}, []string{"ddagrab", "hwdownload"}), time.Now().Add(startupBudget), run, func(enc string, _ Frame) error { selected = enc; return nil })
	if err != nil || calls != 2 || selected != "libx264" {
		t.Fatal(calls, selected, err)
	}
}

func TestFFmpegSyntheticAnnexB(t *testing.T) {
	engine := media.New(nil, media.Config{})
	if !engine.FFmpegAvailable() {
		t.Skip("FFmpeg unavailable")
	}
	ctx, cancel := context.WithTimeout(t.Context(), 30*time.Second)
	defer cancel()
	hardware, err := engine.ProbeEncoders(ctx)
	if err != nil {
		t.Fatal(err)
	}
	encoders := []string{"libx264"}
	if hardware.H264.Usable {
		encoders = append(encoders, "h264_nvenc")
	}
	for _, enc := range encoders {
		t.Run(enc, func(t *testing.T) {
			spec := CaptureSpec{Width: 320, Height: 180, FPS: 15, BitrateKbps: 800}
			args := []string{"-nostdin", "-hide_banner", "-v", "error", "-f", "lavfi", "-i", "testsrc2=size=320x180:rate=15", "-frames:v", "34"}
			args = append(args, encoderArgs(spec, enc)...)
			var frames, keys int
			err := engine.RunFFmpeg(ctx, args, func(r io.Reader) error {
				return SplitAnnexB(r, func(f Frame) error {
					f.PTSUs = uint64(frames) * 1000000 / 15
					var wire bytes.Buffer
					if err := WritePacket(&wire, f); err != nil {
						return err
					}
					got, err := ReadPacket(&wire)
					if err != nil || !bytes.Equal(f.Payload, got.Payload) || f.PTSUs != got.PTSUs || f.Flags != got.Flags {
						return errFrame
					}
					frames++
					var types []byte
					for _, part := range bytes.Split(got.Payload, startCode)[1:] {
						if len(part) == 0 {
							return errFrame
						}
						types = append(types, part[0]&31)
					}
					if got.Flags&FlagKeyframe != 0 {
						keys++
						i := slices.Index(types, 5)
						if i < 2 || types[i-2] != 7 || types[i-1] != 8 {
							return errFrame
						}
					} else if !slices.Contains(types, 1) || slices.Contains(types, 5) {
						return errFrame
					}
					return nil
				})
			})
			if err != nil || frames != 34 || keys < 2 {
				t.Fatalf("%s: %d frames, %d IDRs: %v", enc, frames, keys, err)
			}
			t.Logf("%s round-tripped %d pictures including %d IDRs", enc, frames, keys)
		})
	}
}

func TestCancelSyntheticCapture(t *testing.T) {
	engine := media.New(nil, media.Config{})
	if !engine.FFmpegAvailable() {
		t.Skip("FFmpeg unavailable")
	}
	ctx, cancel := context.WithTimeout(t.Context(), 15*time.Second)
	defer cancel()
	spec := CaptureSpec{Width: 320, Height: 180, FPS: 30, BitrateKbps: 800}
	args := []string{"-nostdin", "-hide_banner", "-v", "error", "-re", "-f", "lavfi", "-i", "testsrc2=size=320x180:rate=30"}
	args = append(args, encoderArgs(spec, "libx264")...)
	var stopped time.Time
	err := engine.RunFFmpeg(ctx, args, func(r io.Reader) error {
		return SplitAnnexB(r, func(f Frame) error {
			if stopped.IsZero() {
				stopped = time.Now()
				cancel()
			}
			return ctx.Err()
		})
	})
	if !errors.Is(err, context.Canceled) || stopped.IsZero() || time.Since(stopped) > 2*time.Second {
		t.Fatalf("synthetic capture shutdown %v, %v", time.Since(stopped), err)
	}
	t.Logf("FFmpeg exited %v after cancellation", time.Since(stopped))
}

func TestRemoteCandidates(t *testing.T) {
	s := CaptureSpec{Monitor: Monitor{hasDXGI: true, dxgiIdx: 2, Width: 1920, Height: 1080}, Width: 1280, Height: 720, FPS: 30, BitrateKbps: 4000}
	filters := []string{"scale_d3d11", "ddagrab", "hwdownload"}
	got := candidates(s, []string{"h264_amf", "h264_qsv", "h264_nvenc"}, filters)
	var want []candidate
	for _, enc := range []string{"h264_nvenc", "h264_qsv", "h264_amf", "libx264"} {
		if enc != "libx264" {
			want = append(want, candidate{enc, gpuScale})
		}
		want = append(want, candidate{enc, readback}, candidate{enc, gdi})
	}
	if !slices.Equal(got, want) {
		t.Fatal(got)
	}
	for _, c := range got {
		cmd := strings.Join(append(c.sourceArgs(s), encoderArgs(s, c.encoder)...), " ")
		if c.source == gpuScale && (!strings.Contains(cmd, "ddagrab=output_idx=2:framerate=30:draw_mouse=1,scale_d3d11=1280:720:format=nv12") || (strings.Contains(cmd, "hwdownload") != (c.encoder == "h264_qsv"))) {
			t.Fatal(cmd)
		}
		if c.encoder == "h264_qsv" && !strings.Contains(cmd, "-async_depth 1 -pix_fmt nv12") {
			t.Fatal(cmd)
		}
		if c.encoder == "h264_amf" && (!strings.Contains(cmd, "-usage ultralowlatency") || !strings.Contains(cmd, "constrained_baseline")) {
			t.Fatal(cmd)
		}
	}
	if got := candidates(s, encoderOrder, filters[1:]); len(got) != 8 || got[0].source != readback {
		t.Fatal(got)
	}
	if got := candidates(s, encoderOrder, nil); len(got) != 4 || got[0].source != gdi {
		t.Fatal(got)
	}
	s.Width, s.Height = 1920, 1080
	first := candidates(s, encoderOrder, filters[1:])[0]
	if first.source != direct || strings.Contains(strings.Join(first.sourceArgs(s), " "), "hwdownload") {
		t.Fatal(first)
	}
}

func TestCaptureFirstPictureDeadlineAndCancellation(t *testing.T) {
	spec := CaptureSpec{Width: 1280, Height: 720, FPS: 30, BitrateKbps: 4000}
	idr := bytes.Join([][]byte{nal(7, 1), nal(8, 1), nal(5, 0x80)}, nil)
	options := func() []candidate { return candidates(spec, encoderOrder, nil) }
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	var commands []string
	run := func(attempt context.Context, args []string, consume func(io.Reader) error) error {
		enc := args[slices.Index(args, "-c:v")+1]
		commands = append(commands, enc)
		switch enc {
		case "h264_nvenc":
			<-attempt.Done()
			return attempt.Err()
		case "h264_qsv":
			return consume(bytes.NewReader(nal(5, 0x80))) // missing SPS/PPS
		case "h264_amf":
			return consume(bytes.NewReader(nal(1, 0x80))) // non-IDR
		}
		return consume(bytes.NewReader(idr))
	}
	c := new(WindowsCapture)
	var sent int
	emit := func(enc string, f Frame) error {
		sent++
		if enc != "libx264" || f.Flags&FlagKeyframe == 0 {
			t.Fatal(enc, f)
		}
		return nil
	}
	if err := c.captureWith(ctx, spec, "tool", options(), time.Now().Add(500*time.Millisecond), run, emit); err != nil || sent != 1 || strings.Join(commands, ",") != "h264_nvenc,h264_qsv,h264_amf,libx264" {
		t.Fatal(err, commands, sent)
	}
	commands = nil
	timer := time.AfterFunc(50*time.Millisecond, cancel)
	defer timer.Stop()
	if err := c.captureWith(ctx, spec, "tool", options(), time.Now().Add(startupBudget), run, emit); err != context.Canceled || len(commands) != 1 || sent != 1 {
		t.Fatal(err, commands, sent)
	}
}

func TestVerifiedCaptureCacheAndStreamFailure(t *testing.T) {
	spec := CaptureSpec{Width: 1280, Height: 720, FPS: 30, BitrateKbps: 4000}
	c := new(WindowsCapture)
	var calls []string
	fail := false
	run := func(ctx context.Context, args []string, consume func(io.Reader) error) error {
		enc := args[slices.Index(args, "-c:v")+1]
		calls = append(calls, enc)
		if enc == "h264_nvenc" {
			return media.ErrTool
		}
		if err := consume(bytes.NewReader(bytes.Join([][]byte{nal(7, 1), nal(8, 1), nal(5, 0x80)}, nil))); err != nil {
			return err
		}
		if fail {
			return io.ErrUnexpectedEOF
		}
		return nil
	}
	check := func(tool, want string, wantErr error) {
		t.Helper()
		calls = nil
		err := c.captureWith(t.Context(), spec, tool, candidates(spec, encoderOrder, nil), time.Now().Add(startupBudget), run, func(string, Frame) error { return nil })
		if err != wantErr || strings.Join(calls, ",") != want {
			t.Fatal(err, calls)
		}
	}
	check("A", "h264_nvenc,h264_qsv", nil)
	check("A", "h264_qsv", nil)
	check("B", "h264_nvenc,h264_qsv", nil)
	check("A", "h264_qsv", nil)
	spec.Monitor.dxgiIdx++
	check("B", "h264_nvenc,h264_qsv", nil)
	spec.Monitor.dxgiIdx--
	fail = true
	check("B", "h264_qsv", io.ErrUnexpectedEOF)
	fail = false
	check("B", "h264_nvenc,h264_qsv", nil)
}

func TestCaptureTriesDirectThenReadbackThenGDI(t *testing.T) {
	spec := CaptureSpec{Monitor: Monitor{hasDXGI: true, Width: 1280, Height: 720}, Width: 1280, Height: 720, FPS: 30, BitrateKbps: 4000}
	options := candidates(spec, []string{"h264_nvenc"}, []string{"ddagrab", "hwdownload"})
	var calls int
	run := func(ctx context.Context, args []string, consume func(io.Reader) error) error {
		calls++
		cmd := strings.Join(args, " ")
		switch calls {
		case 1:
			if !strings.Contains(cmd, "ddagrab") || strings.Contains(cmd, "hwdownload") {
				t.Fatal(cmd)
			}
		case 2:
			if !strings.Contains(cmd, "hwdownload,format=bgra,scale=") {
				t.Fatal(cmd)
			}
		case 3:
			if !strings.Contains(cmd, "-f gdigrab") {
				t.Fatal(cmd)
			}
			return consume(bytes.NewReader(bytes.Join([][]byte{nal(7, 1), nal(8, 1), nal(5, 0x80)}, nil)))
		default:
			t.Fatal(cmd)
		}
		return media.ErrTool
	}
	var encoder string
	err := new(WindowsCapture).captureWith(t.Context(), spec, "tool", options, time.Now().Add(startupBudget), run, func(enc string, _ Frame) error { encoder = enc; return nil })
	if err != nil || calls != 3 || encoder != "h264_nvenc" {
		t.Fatal(err, calls, encoder)
	}
}
