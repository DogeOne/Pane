package media

import (
	"bytes"
	"context"
	"crypto/rand"
	"encoding/json"
	"fmt"
	"image/jpeg"
	"math"
	"slices"
	"strings"
	"time"

	"pane/daemon/internal/crypto"
	"pane/daemon/internal/files"
)

type ThumbnailRequest struct {
	Source
	MaxSize int `json:"maxSize,omitzero"`
}

type FilmstripRequest struct {
	Source
	FrameCount int `json:"frameCount,omitzero"`
	FrameWidth int `json:"frameWidth,omitzero"`
}

type Preview struct {
	Source
	ContentType  string  `json:"contentType"`
	DurationMs   int64   `json:"durationMs,omitzero"`
	Width        int     `json:"width,omitzero"`
	Height       int     `json:"height,omitzero"`
	FrameWidth   int     `json:"frameWidth,omitzero"`
	FrameHeight  int     `json:"frameHeight,omitzero"`
	Cols         int     `json:"cols,omitzero"`
	Rows         int     `json:"rows,omitzero"`
	TimestampsMs []int64 `json:"timestampsMs,omitempty"`
	Data         string  `json:"dataBase64Url"`
}

// DecodeWire's round trip rejects explicit zeroes and nulls on optional
// fields, so only an omitted value selects a default.
func (p *Peer) Thumbnail(ctx context.Context, req ThumbnailRequest) (Preview, error) {
	if req.MaxSize == 0 {
		req.MaxSize = 320
	}
	if req.MaxSize < 64 || req.MaxSize > 512 {
		return Preview{}, crypto.ErrWire
	}
	return p.preview(ctx, req.Source, req.MaxSize, 0, p.engine.thumbnails)
}

func (p *Peer) Filmstrip(ctx context.Context, req FilmstripRequest) (Preview, error) {
	if req.FrameCount == 0 {
		req.FrameCount = 24
	}
	if req.FrameWidth == 0 {
		req.FrameWidth = 160
	}
	if req.FrameCount < 4 || req.FrameCount > 40 || req.FrameWidth < 80 || req.FrameWidth > 240 {
		return Preview{}, crypto.ErrWire
	}
	return p.preview(ctx, req.Source, req.FrameWidth, req.FrameCount, p.engine.filmstrips)
}

func (p *Peer) preview(parent context.Context, ref Source, width, count int, cache *previewCache) (Preview, error) {
	if !crypto.ValidID(ref.FileID) || !crypto.ValidID(ref.Version.FileID) || ref.Version.Size < 0 {
		return Preview{}, crypto.ErrWire
	}
	ctx, end, err := p.begin(parent, rand.Text())
	if err != nil {
		return Preview{}, err
	}
	defer end()
	ctx, stop := context.WithTimeout(ctx, 30*time.Second)
	defer stop()
	reader, err := p.engine.registry.OpenVerifiedReader(ctx, p.device, files.SnapshotID(ref.FileID), files.Preview, &ref.Version)
	if err != nil {
		return Preview{}, err
	}
	defer reader.Close()

	key := previewKey{reader.Version(), reader.ChangeTime(), width, count}
	result, hit := cache.get(key)
	if !hit && count == 0 && zipHeader(reader) {
		// Keep archives on the verified pin, including unsupported ZIPs.
		result, err = apkThumbnail(reader, key.version.Size, width)
	} else if !hit {
		// Expiry and policy changes also terminate tools blocked in a decoder,
		// even when it is not currently requesting bytes over HTTP.
		work, cancel := context.WithCancel(ctx)
		defer cancel()
		go func() {
			select {
			case <-reader.Done():
				cancel()
			case <-work.Done():
			}
		}()
		err = p.engine.withFeeder(work, reader, func(f *feeder) error {
			meta, err := p.engine.previewInfo(work, f)
			if err != nil {
				return err
			}
			if count == 0 {
				result, err = p.engine.thumbnail(work, f, meta, width)
			} else if meta.duration > 0 {
				result, err = p.engine.filmstrip(work, f, meta, width, count)
			} else {
				return ErrMedia
			}
			return err
		})
	}
	if ctx.Err() != nil {
		if ctx.Err() == context.DeadlineExceeded && parent.Err() == nil {
			return Preview{}, ErrMedia
		}
		return Preview{}, ctx.Err()
	}
	// Recheck the pin after encoding, including on a cache hit.
	if _, check := reader.ReadAt(nil, 0); check != nil {
		return Preview{}, check
	}
	if err != nil {
		return Preview{}, ErrMedia
	}
	if !hit {
		result.ContentType = "image/jpeg"
		cache.put(key, result)
	}
	result.Source = ref
	result.TimestampsMs = slices.Clone(result.TimestampsMs)
	return result, nil
}

const previewFormats = playbackFormats + ",mpeg,asf,jpeg_pipe,png_pipe,webp_pipe,webp_anim,bmp_pipe,gif,gif_pipe"

type previewMeta struct {
	stream        string
	duration      int64 // zero only for images
	videoDuration int64 // may be absent or shorter than the audio
	aspect        float64
	transport     bool
}

// Probe the container, not the filename. No packet scan or playback slot is
// needed. Use display geometry (including rotation) for the sprite cells.
func (e *Engine) previewInfo(ctx context.Context, f *feeder) (previewMeta, error) {
	var data []byte
	args := []string{"-threads", "1", "-show_entries",
		"format=format_name,duration,start_time:format_tags=major_brand:stream=index,codec_type,width,height,duration,sample_aspect_ratio:stream_disposition=attached_pic:stream_side_data=rotation", "-of", "json"}
	if err := e.run(ctx, "ffprobe", f.args(previewFormats, args, nil), collect(&data, 1<<20)); err != nil {
		return previewMeta{}, err
	}
	var probe struct {
		Format struct {
			Name     string `json:"format_name"`
			Duration string
			Start    string `json:"start_time"`
			Tags     struct {
				Brand string `json:"major_brand"`
			}
		}
		Streams []struct {
			Track
			SAR      string                   `json:"sample_aspect_ratio"`
			SideData []struct{ Rotation int } `json:"side_data_list"`
		}
	}
	if json.Unmarshal(data, &probe) != nil {
		return previewMeta{}, ErrMedia
	}
	format := probe.Format
	meta := previewMeta{transport: format.Name == "mpegts"}
	switch format.Name {
	case "jpeg_pipe", "png_pipe", "webp_pipe", "webp_anim", "bmp_pipe", "gif", "gif_pipe":
	default:
		switch format.Tags.Brand {
		case "avif", "avis", "heic", "heix", "hevc", "hevx", "mif1", "msf1":
		default:
			meta.duration, _ = millis(format.Duration)
			start, _ := millis(format.Start)
			if strings.Contains(format.Name, "matroska") && start > 0 && meta.duration > start {
				meta.duration -= start
			}
			if meta.duration <= 0 {
				return previewMeta{}, ErrMedia
			}
		}
	}
	for _, stream := range probe.Streams {
		if stream.Type != "video" || stream.Disposition.Attached != 0 || stream.Width <= 0 || stream.Height <= 0 {
			continue
		}
		meta.stream = stream.ID()
		meta.videoDuration, _ = millis(stream.Duration)
		meta.aspect = float64(stream.Width) / float64(stream.Height)
		if sar := rate(strings.Replace(stream.SAR, ":", "/", 1)); sar > 0 && !math.IsInf(sar, 0) {
			meta.aspect *= sar
		}
		for _, side := range stream.SideData {
			if side.Rotation%180 != 0 {
				meta.aspect = 1 / meta.aspect
			}
		}
		return meta, nil
	}
	return previewMeta{}, ErrMedia
}

func (e *Engine) thumbnail(ctx context.Context, f *feeder, meta previewMeta, size int) (Preview, error) {
	before := []string{"-nostdin", "-threads", "1", "-filter_threads", "1"}
	var seek []string
	if meta.duration >= 2000 {
		seek = []string{"-ss", seconds(min(meta.duration*15/100, 10000))}
	}
	scale := fmt.Sprintf("scale=w='min(iw,%d)':h='min(ih,%d)':force_original_aspect_ratio=decrease:reset_sar=1", size, size)
	after := []string{"-map", "0:" + meta.stream, "-frames:v", "1", "-vf", scale, "-c:v", "mjpeg", "-threads", "1", "-q:v", "4", "-f", "image2pipe", "pipe:1"}
	var data []byte
	err := e.run(ctx, "ffmpeg", f.args(previewFormats, append(before, seek...), after), collect(&data, 2<<20))
	// A transport stream can seek past its last decodable keyframe. In
	// that case decode just the intro (at most ten seconds) up to the target.
	if len(seek) != 0 && len(data) == 0 && ctx.Err() == nil {
		err = e.run(ctx, "ffmpeg", f.args(previewFormats, before, append(seek, after...)), collect(&data, 2<<20))
	}
	if err != nil {
		return Preview{}, err
	}
	config, err := jpeg.DecodeConfig(bytes.NewReader(data))
	if err != nil || config.Width <= 0 || config.Height <= 0 || config.Width > size || config.Height > size {
		return Preview{}, ErrMedia
	}
	return Preview{Width: config.Width, Height: config.Height, DurationMs: meta.duration, Data: crypto.Encode(data)}, nil
}
