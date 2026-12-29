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
	err := captureWith(t.Context(), spec, []string{"h264_nvenc", "libx264"}, run, func(enc string, _ Frame) error { selected = enc; return nil })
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
	err := captureWith(t.Context(), spec, []string{"h264_nvenc", "libx264"}, run, func(enc string, _ Frame) error { selected = enc; return nil })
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
