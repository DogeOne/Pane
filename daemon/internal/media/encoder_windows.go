package media

import (
	"bytes"
	"context"
	"time"
)

type Encoder struct {
	Name, Profile  string
	Listed, Usable bool
}

type Encoders struct{ H264, HEVC Encoder }

// RefreshTools invalidates the playback probe without restarting active jobs.
// Only the desktop can pass a new automatically discovered directory.
func (e *Engine) RefreshTools(ctx context.Context, discovered *string) {
	select {
	case e.probing <- struct{}{}:
		if discovered != nil {
			e.toolsMu.Lock()
			e.config.FFmpegDir = *discovered
			e.toolsMu.Unlock()
		}
		e.hardware = nil
		<-e.probing
	case <-ctx.Done():
	}
}

// ProbeEncoders reports a build's declarations separately from actual encoding
// with the installed GPU and driver. Cache only a completed, uncancelled run.
func (e *Engine) ProbeEncoders(ctx context.Context) (Encoders, error) {
	select {
	case e.probing <- struct{}{}:
		defer func() { <-e.probing }()
	case <-ctx.Done():
		return Encoders{}, ctx.Err()
	}
	if e.hardware != nil {
		return *e.hardware, nil
	}
	ctx, cancel := context.WithTimeout(ctx, 12*time.Second)
	defer cancel()
	var listing []byte
	if err := e.run(ctx, "ffmpeg", []string{"-hide_banner", "-encoders"}, collect(&listing, 1<<20)); err != nil {
		return Encoders{}, err
	}
	test := func(name, profile, format string) Encoder {
		enc := Encoder{Name: name, Profile: profile, Listed: bytes.Contains(listing, []byte(" "+name+" "))}
		if enc.Listed {
			args := []string{"-nostdin", "-v", "error", "-f", "lavfi", "-i", "color=size=256x144:rate=30", "-frames:v", "3", "-c:v", name, "-profile:v", profile, "-bf", "0", "-preset", "p4", "-tune", "ll", "-f", format, "pipe:1"}
			var stream []byte
			enc.Usable = e.run(ctx, "ffmpeg", args, collect(&stream, 1<<20)) == nil && len(stream) > 0
		}
		return enc
	}
	result := Encoders{test("h264_nvenc", "high", "h264"), test("hevc_nvenc", "main", "hevc")}
	if ctx.Err() != nil {
		return Encoders{}, ctx.Err()
	}
	e.hardware = &result
	return result, nil
}
