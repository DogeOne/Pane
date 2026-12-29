package media

import (
	"bytes"
	"context"
	"fmt"
	"image"
	"image/draw"
	"image/jpeg"
	"io"
	"math"
	"slices"
	"strconv"
	"strings"
	"sync"

	"pane/daemon/internal/crypto"
)

func autoFrameCount(span int64, window bool) int {
	frames := func(interval, low, high int64) int {
		return int(min(max((span+interval-1)/interval, low), high))
	}
	if window {
		switch {
		case span <= 60_000:
			return frames(2_000, 8, 36)
		case span <= 360_000:
			return frames(5_000, 12, 60)
		default:
			return frames(10_000, 24, 60)
		}
	}
	switch {
	case span <= 15_000:
		return frames(1_000, 4, 15)
	case span <= 60_000:
		return frames(2_000, 8, 36)
	case span <= 600_000:
		return frames(5_000, 24, 96)
	case span <= 1_800_000:
		return frames(12_000, 60, 120)
	default:
		return frames(30_000, 96, 120)
	}
}

type filmstripPlan struct {
	duration, span int64
	width          int
	times          []int64
}

func planFilmstrip(meta previewMeta, key previewKey) (filmstripPlan, error) {
	// Audio can extend beyond the selected video. Keep the filmstrip on
	// the playable video timeline without changing the thumbnail duration.
	duration := meta.duration
	if meta.videoDuration > 0 {
		duration = min(duration, meta.videoDuration)
	}
	end := duration
	if key.hasWindow {
		end = min(end, key.endMs)
	}
	if key.startMs >= end {
		return filmstripPlan{}, ErrMedia
	}
	span := end - key.startMs
	count, width := key.count, key.width
	// One distinct millisecond per tile is required after clipping to EOF.
	// Only an automatic count can be reduced to fit.
	if count == 0 {
		count = int(min(int64(autoFrameCount(span, key.hasWindow)), span))
	} else if int64(count) > span {
		return filmstripPlan{}, ErrMedia
	}
	if width == 0 {
		width = 160
		if count > 40 {
			width = 120
		}
	}
	times := make([]int64, count)
	for i := range times {
		times[i] = key.startMs + span*int64(i)/int64(count)
	}
	return filmstripPlan{duration: duration, span: span, width: width, times: times}, nil
}

func (e *Engine) filmstrip(ctx context.Context, f *feeder, meta previewMeta, key previewKey) (Preview, error) {
	plan, err := planFilmstrip(meta, key)
	if err != nil {
		return Preview{}, err
	}
	width, times := plan.width, plan.times
	count := len(times)
	height := 2 * int(math.Round(min(float64(width), float64(width)/meta.aspect/2)))
	height = max(32, height)
	cols := min(count, 10)
	rows := (count + cols - 1) / cols
	sheet := image.NewRGBA(image.Rect(0, 0, cols*width, rows*height))
	scale := fmt.Sprintf("scale=%d:%d:flags=fast_bilinear,setsar=1", width, height)
	rect := func(i int) image.Rectangle {
		return image.Rect(0, 0, width, height).Add(image.Pt(i%cols*width, i/cols*height))
	}
	// Independent workers write disjoint cells. A clean EOF between
	// frames can mean the remaining targets outlast the last frame PTS.
	decoded := make([]bool, count)
	readTiles := func(first, n int) output {
		return func(r io.Reader) error {
			tile := image.NewRGBA(image.Rect(0, 0, width, height))
			for i := first; i < first+n; i++ {
				if _, err := io.ReadFull(r, tile.Pix); err == io.EOF {
					break
				} else if err != nil {
					return ErrMedia
				}
				draw.Draw(sheet, rect(i), tile, image.Point{}, draw.Src)
				decoded[i] = true
			}
			return nil
		}
	}

	// Short spans need one bounded decode. Longer spans use separate
	// demuxer seeks, grouping adjacent tiles per process.
	rawVideo := []string{"-fps_mode", "passthrough", "-threads", "1", "-pix_fmt", "rgba", "-f", "rawvideo", "pipe:1"}
	if plan.span <= 15_000 {
		before := []string{"-nostdin", "-threads", "1", "-filter_threads", "1"}
		seek, preroll := meta.tileSeek(times[0])
		if seek > 0 {
			// Keep frames from the preceding keyframe, including the one
			// already on screen at time zero. The fps filter samples them
			// in presentation order, unlike the single-frame seeks below.
			before = append(before, "-ss", seconds(seek), "-noaccurate_seek")
		}
		// Round a frame's onset up to its first visible millisecond, then
		// sample from zero. Bound the decode on the shifted timeline so the
		// keyframe preroll does not consume the requested span.
		filter := fmt.Sprintf("settb=AVTB,setpts=(ceil(PTS/1000)-%d)*1000,trim=end=%s,fps=%d/%d:start_time=0:round=up,%s",
			preroll, seconds(plan.span), count*1000, plan.span, scale)
		after := []string{"-map", "0:" + meta.stream, "-frames:v", strconv.Itoa(count), "-vf", filter}
		args := f.args(previewFormats, before, append(after, rawVideo...))
		if err := e.run(ctx, "ffmpeg", args, readTiles(0, count)); err != nil {
			return Preview{}, err
		}
	} else {
		work, cancel := context.WithCancelCause(ctx)
		defer cancel(nil)
		const workers, batch = 4, 6
		var wg sync.WaitGroup
		for start := range workers {
			wg.Go(func() {
				for first := start * batch; first < count && work.Err() == nil; first += workers * batch {
					group := times[first:min(first+batch, count)]
					args := f.seekTiles(meta, group, scale)
					err := e.run(work, "ffmpeg", append(args, rawVideo...), readTiles(first, len(group)))
					if err != nil {
						cancel(err)
						return
					}
				}
			})
		}
		wg.Wait()
		if err := context.Cause(work); err != nil {
			return Preview{}, err
		}
	}
	// Wait for every batch before extending the last complete frame over
	// the trailing cells. Never conceal a missing first frame or a gap.
	if end := slices.Index(decoded, false); end >= 0 {
		if end == 0 || slices.Contains(decoded[end:], true) {
			return Preview{}, ErrMedia
		}
		for i := end; i < count; i++ {
			draw.Draw(sheet, rect(i), sheet, rect(end-1).Min, draw.Src)
		}
	}
	var buf bytes.Buffer
	quality := 80
	if count > 40 {
		quality = 75
	}
	// Keep the requested geometry even for high-entropy portrait sheets.
	for _, q := range [...]int{quality, 55, 35, 20} {
		if ctx.Err() != nil {
			return Preview{}, ErrMedia
		}
		buf.Reset()
		if err := jpeg.Encode(&buf, sheet, &jpeg.Options{Quality: q}); err != nil || ctx.Err() != nil {
			return Preview{}, ErrMedia
		}
		if buf.Len() <= maxPayload {
			return Preview{FrameWidth: width, FrameHeight: height, Cols: cols, Rows: rows, DurationMs: plan.duration,
				TimestampsMs: times, Data: crypto.Encode(buf.Bytes())}, nil
		}
	}
	return Preview{}, ErrMedia
}

// MPEG-TS lacks a keyframe index. A seek may land beyond the last
// keyframe, so allow bounded decoder preroll and trim it before sampling.
func (meta previewMeta) tileSeek(ms int64) (seek, preroll int64) {
	if meta.transport {
		preroll = min(ms, 10_000)
	}
	return ms - preroll, preroll
}

// Input -ss range-seeks to the preceding keyframe, then FFmpeg's default
// accurate seeking decodes up to the requested time, even for long GOPs.
func (f *feeder) seekTiles(meta previewMeta, times []int64, scale string) []string {
	args := []string{"-hide_banner", "-v", "error", "-nostdin", "-filter_threads", "1", "-filter_complex_threads", "1"}
	var graph, labels strings.Builder
	for i, ms := range times {
		args = append(args, "-threads", "1", "-initial_request_size", "65536", "-request_size", "262144", "-multiple_requests", "1")
		seek, preroll := meta.tileSeek(ms)
		filter := scale
		if preroll > 0 {
			filter = "trim=start=" + seconds(preroll) + "," + scale
		}
		if seek > 0 {
			args = append(args, "-ss", seconds(seek))
		}
		args = f.appendInput(args, previewFormats)
		if len(times) == 1 {
			return append(args, "-map", "0:"+meta.stream, "-vf", filter, "-frames:v", "1")
		}
		fmt.Fprintf(&graph, "[%d:%s]%s,trim=end_frame=1,setpts=PTS-STARTPTS[t%d];", i, meta.stream, filter, i)
		fmt.Fprintf(&labels, "[t%d]", i)
	}
	// Concatenating single frames preserves earlier tiles when the last
	// input reaches EOF before its target and emits no picture.
	fmt.Fprintf(&graph, "%sconcat=n=%d:v=1:a=0[tiles]", labels.String(), len(times))
	return append(args, "-filter_complex", graph.String(), "-map", "[tiles]", "-frames:v", strconv.Itoa(len(times)))
}
