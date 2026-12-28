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

func (e *Engine) filmstrip(ctx context.Context, f *feeder, meta previewMeta, width, count int) (Preview, error) {
	// Audio can extend beyond the selected video. Keep the filmstrip on
	// the playable video timeline without changing the thumbnail duration.
	duration := meta.duration
	if meta.videoDuration > 0 {
		duration = min(duration, meta.videoDuration)
	}
	height := 2 * int(math.Round(min(float64(width), float64(width)/meta.aspect/2)))
	height = max(32, height)
	cols := min(count, 6)
	rows := (count + cols - 1) / cols
	times := make([]int64, count)
	for i := range times {
		times[i] = duration * int64(i) / int64(count)
	}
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

	// Short clips need one bounded decode. Longer inputs use separate
	// demuxer seeks, grouping up to three adjacent tiles per process.
	rawVideo := []string{"-fps_mode", "passthrough", "-threads", "1", "-pix_fmt", "rgba", "-f", "rawvideo", "pipe:1"}
	if duration <= 15000 {
		filter := fmt.Sprintf("fps=%d/%d:start_time=0:round=up,%s", count*1000, duration, scale)
		before := []string{"-nostdin", "-threads", "1", "-filter_threads", "1", "-t", "15"}
		after := []string{"-map", "0:" + meta.stream, "-frames:v", strconv.Itoa(count), "-vf", filter}
		args := f.args(previewFormats, before, append(after, rawVideo...))
		if err := e.run(ctx, "ffmpeg", args, readTiles(0, count)); err != nil {
			return Preview{}, err
		}
	} else {
		work, cancel := context.WithCancelCause(ctx)
		defer cancel(nil)
		const workers, batch = 2, 3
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
	if ctx.Err() != nil || jpeg.Encode(&buf, sheet, &jpeg.Options{Quality: 80}) != nil || buf.Len() > maxPayload {
		return Preview{}, ErrMedia
	}
	return Preview{FrameWidth: width, FrameHeight: height, Cols: cols, Rows: rows, DurationMs: duration,
		TimestampsMs: times, Data: crypto.Encode(buf.Bytes())}, nil
}

// Input -ss range-seeks to the preceding keyframe, then FFmpeg's default
// accurate seeking decodes up to the requested time, even for long GOPs.
func (f *feeder) seekTiles(meta previewMeta, times []int64, scale string) []string {
	args := []string{"-hide_banner", "-v", "error", "-nostdin", "-filter_complex_threads", "1"}
	var graph, labels strings.Builder
	for i, ms := range times {
		args = append(args, "-threads", "1", "-initial_request_size", "65536", "-request_size", "262144", "-multiple_requests", "1")
		// MPEG-TS lacks a keyframe index. A time seek can land between
		// keyframes or beyond the final one. Allow bounded decoder preroll
		// and discard frames before the target.
		filter := scale
		if meta.transport && ms > 0 {
			preroll := min(ms, 10000)
			ms -= preroll
			filter = "trim=start=" + seconds(preroll) + "," + scale
		}
		if ms > 0 {
			args = append(args, "-ss", seconds(ms))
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
