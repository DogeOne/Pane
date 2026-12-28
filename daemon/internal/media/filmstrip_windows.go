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
	"strconv"
	"strings"
	"sync"

	"pane/daemon/internal/crypto"
)

func (e *Engine) filmstrip(ctx context.Context, f *feeder, meta previewMeta, width, count int) (Preview, error) {
	height := 2 * int(math.Round(min(float64(width), float64(width)/meta.aspect/2)))
	height = max(32, height)
	cols := min(count, 6)
	rows := (count + cols - 1) / cols
	times := make([]int64, count)
	for i := range times {
		times[i] = meta.duration * int64(i) / int64(count)
	}
	sheet := image.NewRGBA(image.Rect(0, 0, cols*width, rows*height))
	scale := fmt.Sprintf("scale=%d:%d:flags=fast_bilinear,setsar=1", width, height)

	// Short clips need one bounded decode. Longer inputs use separate
	// demuxer seeks, grouping up to three adjacent tiles per process.
	// All workers write disjoint rectangles before the single JPEG encode.
	output := []string{"-fps_mode", "passthrough", "-threads", "1", "-pix_fmt", "rgba", "-f", "rawvideo", "pipe:1"}
	if meta.duration <= 15000 {
		filter := fmt.Sprintf("fps=%d/%d:start_time=0:round=up,%s", count*1000, meta.duration, scale)
		before := []string{"-nostdin", "-threads", "1", "-filter_threads", "1", "-t", "15"}
		after := []string{"-map", "0:" + meta.stream, "-frames:v", strconv.Itoa(count), "-vf", filter}
		args := f.args(previewFormats, before, append(after, output...))
		err := e.run(ctx, "ffmpeg", args, func(r io.Reader) error {
			tile := image.NewRGBA(image.Rect(0, 0, width, height))
			for i := range times {
				if _, err := io.ReadFull(r, tile.Pix); err != nil {
					return ErrMedia
				}
				dst := tile.Rect.Add(image.Pt(i%cols*width, i/cols*height))
				draw.Draw(sheet, dst, tile, image.Point{}, draw.Src)
			}
			return nil
		})
		if err != nil {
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
					args := f.seekTiles(meta, group, scale, meta.duration > int64(count)*15000)
					err := e.run(work, "ffmpeg", append(args, output...), func(r io.Reader) error {
						row := image.NewRGBA(image.Rect(0, 0, len(group)*width, height))
						if _, err := io.ReadFull(r, row.Pix); err != nil {
							return ErrMedia
						}
						dst := row.Rect.Add(image.Pt(first%cols*width, first/cols*height))
						draw.Draw(sheet, dst, row, image.Point{}, draw.Src)
						return nil
					})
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
	var buf bytes.Buffer
	if ctx.Err() != nil || jpeg.Encode(&buf, sheet, &jpeg.Options{Quality: 80}) != nil || buf.Len() > maxPayload {
		return Preview{}, ErrMedia
	}
	return Preview{FrameWidth: width, FrameHeight: height, Cols: cols, Rows: rows, DurationMs: meta.duration,
		TimestampsMs: times, Data: crypto.Encode(buf.Bytes())}, nil
}

// Limit readahead during probing and seeking. With sparse samples the
// preceding keyframe avoids decoding whole GOPs at the original resolution.
func (f *feeder) seekTiles(meta previewMeta, times []int64, scale string, keyframes bool) []string {
	args := []string{"-hide_banner", "-v", "error", "-nostdin", "-filter_complex_threads", "1"}
	var graph, labels strings.Builder
	for i, ms := range times {
		args = append(args, "-threads", "1", "-initial_request_size", "65536", "-request_size", "262144", "-multiple_requests", "1")
		// MPEG-TS lacks a keyframe index. A time seek can land between
		// keyframes or beyond the final one. Allow bounded decoder preroll
		// for dense sampling, then discard frames before the target.
		filter := scale
		if meta.transport && !keyframes && ms > 0 {
			preroll := min(ms, 10000)
			ms -= preroll
			filter = "trim=start=" + seconds(preroll) + "," + scale
		}
		if ms > 0 {
			args = append(args, "-ss", seconds(ms))
			if keyframes {
				args = append(args, "-noaccurate_seek")
			}
		}
		args = f.appendInput(args, previewFormats)
		if len(times) == 1 {
			return append(args, "-map", "0:"+meta.stream, "-vf", filter, "-frames:v", "1")
		}
		fmt.Fprintf(&graph, "[%d:%s]%s,trim=end_frame=1,setpts=PTS-STARTPTS[t%d];", i, meta.stream, filter, i)
		fmt.Fprintf(&labels, "[t%d]", i)
	}
	fmt.Fprintf(&graph, "%shstack=inputs=%d[row]", labels.String(), len(times))
	return append(args, "-filter_complex", graph.String(), "-map", "[row]", "-frames:v", "1")
}
