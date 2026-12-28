package media

import (
	"context"
	"crypto/rand"
	"encoding/json"
	"math"
	"slices"
	"strconv"
	"strings"
	"time"

	"pane/daemon/internal/crypto"
)

type Track struct {
	Index       int    `json:"index"`
	Type        string `json:"codec_type"`
	Codec       string `json:"codec_name"`
	Width       int    `json:"width"`
	Height      int    `json:"height"`
	BFrames     int    `json:"has_b_frames"`
	PixelFormat string `json:"pix_fmt"`
	AverageRate string `json:"avg_frame_rate"`
	Rate        string `json:"r_frame_rate"`
	StartTime   string `json:"start_time"`
	Duration    string `json:"duration"`
	Disposition struct {
		Attached int `json:"attached_pic"`
	} `json:"disposition"`
	Tags struct {
		Language string `json:"language"`
		Duration string `json:"DURATION"`
	} `json:"tags"`
}

func (t Track) ID() string { return strconv.Itoa(t.Index) }
func (t Track) SubtitleKind() string {
	if t.Type == "subtitle" {
		switch t.Codec {
		case "subrip", "srt", "webvtt", "ass", "ssa", "mov_text":
			return "text"
		case "hdmv_pgs_subtitle", "dvd_subtitle", "dvb_subtitle":
			return "bitmap"
		}
	}
	return ""
}

type Info struct {
	Container                    string
	StartMs, DurationMs, Bitrate int64
	Video                        Track
	Streams                      []Track
	VFR                          bool
	// Bounded sample, not a whole-film index. Keyframe PTS are normalized.
	Keyframes    []int64
	MaxGOPFrames int
	MaxGOPMs     int64
}

// ProbeTrack keeps the original ffprobe fields, including tags, on the wire.
type ProbeTrack struct {
	Track
	Language string `json:"language,omitzero"`
	Kind     string `json:"subtitleKind,omitzero"`
}

func (i Info) ProbeTracks() []ProbeTrack {
	tracks := make([]ProbeTrack, len(i.Streams))
	for n, t := range i.Streams {
		tracks[n] = ProbeTrack{Track: t, Language: t.Tags.Language, Kind: t.SubtitleKind()}
	}
	return tracks
}

func (i Info) find(kind, id string) (Track, bool) {
	for _, t := range i.Streams {
		if t.Type == kind && (id == t.ID() || id == "default") {
			return t, true
		}
	}
	return Track{}, false
}

func millis(s string) (int64, bool) {
	n, err := strconv.ParseFloat(s, 64)
	if err != nil || math.IsNaN(n) || math.Abs(n) > crypto.MaxSafeInteger/1000 {
		return 0, false
	}
	return int64(math.Round(n * 1000)), true
}
func seconds(ms int64) string { return strconv.FormatFloat(float64(ms)/1000, 'f', 3, 64) }

type packet struct {
	Index int    `json:"stream_index"`
	PTS   string `json:"pts_time"`
	DTS   string `json:"dts_time"`
	Flags string `json:"flags"`
}

func (e *Engine) packets(ctx context.Context, src *source, interval string, video *Track) ([]packet, error) {
	args := []string{"-read_intervals", interval, "-show_entries", "packet=stream_index,pts_time,dts_time,flags", "-of", "json"}
	if video != nil {
		args = append(args, "-select_streams", video.ID())
	}
	var data []byte
	if err := e.input(ctx, src, "ffprobe", args, nil, collect(&data, 1<<20)); err != nil {
		return nil, err
	}
	var result struct{ Packets []packet }
	if json.Unmarshal(data, &result) != nil || len(result.Packets) == 0 {
		return nil, ErrMedia
	}
	return result.Packets, nil
}

func rate(value string) float64 {
	n, d, _ := strings.Cut(value, "/")
	num, _ := strconv.ParseFloat(n, 64)
	den, _ := strconv.ParseFloat(d, 64)
	if den <= 0 {
		return 0
	}
	return num / den
}

func (i *Info) sample(packets []packet) {
	avg, nominal := rate(i.Video.AverageRate), rate(i.Video.Rate)
	i.VFR = avg > 0 && nominal > 0 && math.Abs(avg-nominal) > 0.001
	var times []int64
	prev := -1
	for n, p := range packets {
		t, ok := millis(p.PTS)
		if !ok {
			continue
		}
		t -= i.StartMs
		times = append(times, t)
		if strings.HasPrefix(p.Flags, "K") {
			if prev >= 0 {
				i.MaxGOPFrames = max(i.MaxGOPFrames, n-prev)
				i.MaxGOPMs = max(i.MaxGOPMs, t-i.Keyframes[len(i.Keyframes)-1])
			}
			prev = n
			i.Keyframes = append(i.Keyframes, t)
		}
	}
	// Some Matroska muxers report identical nominal and average rates.
	// Sort presentation timestamps to exclude decode-order reordering.
	slices.Sort(times)
	for j := 2; j < len(times); j++ {
		if delta := times[j] - times[j-1] - (times[1] - times[0]); delta > 2 || delta < -2 {
			i.VFR = true
		}
	}
}

func (e *Engine) inspect(ctx context.Context, src *source) (Info, error) {
	var result struct {
		Format struct {
			Name     string `json:"format_name"`
			Start    string `json:"start_time"`
			Duration string `json:"duration"`
		}
		Streams []Track
	}
	args := []string{"-show_entries", "format=format_name,start_time,duration:stream=index,codec_type,codec_name,start_time,duration,avg_frame_rate,r_frame_rate,width,height,has_b_frames,pix_fmt:stream_tags=language,duration:stream_disposition=attached_pic", "-of", "json"}
	var data []byte
	if err := e.input(ctx, src, "ffprobe", args, nil, collect(&data, 1<<20)); err != nil {
		return Info{}, err
	}
	if json.Unmarshal(data, &result) != nil {
		return Info{}, ErrMedia
	}
	info := Info{Container: result.Format.Name, Streams: result.Streams}
	info.StartMs, _ = millis(result.Format.Start)
	info.DurationMs, _ = millis(result.Format.Duration)
	for _, t := range info.Streams {
		if t.Type == "video" && t.Disposition.Attached == 0 {
			info.Video = t
			break
		}
	}
	// Matroska Duration from FFmpeg includes the leading timestamp offset.
	// MOV/MP4 reports elapsed time, including any AAC priming edit.
	if strings.Contains(info.Container, "matroska") && info.StartMs > 0 && info.DurationMs > info.StartMs {
		info.DurationMs -= info.StartMs
	}
	if info.DurationMs <= 0 || info.Video.Codec == "" || info.Video.Width <= 0 || info.Video.Height <= 0 {
		return Info{}, ErrMedia
	}
	info.Bitrate = int64(math.Ceil(float64(src.reader.Version().Size) * 8000 / float64(info.DurationMs)))
	packets, err := e.packets(ctx, src, "%+#320", &info.Video)
	if err != nil {
		return Info{}, err
	}
	info.sample(packets)
	return info, nil
}

// FFmpeg's input -ss is source-relative. FFprobe read_intervals seeks using
// absolute timestamps. Demand a real keyframe without reorder or preroll and
// a nearby packet of the chosen audio stream before attempting video copy.
func (e *Engine) aligned(ctx context.Context, src *source, i Info, audio Track, target int64) bool {
	at := i.StartMs + target
	packets, err := e.packets(ctx, src, seconds(at)+"%+#64", nil)
	if err != nil {
		return false
	}
	video, sound := false, false
	for _, p := range packets {
		t, ok := millis(p.PTS)
		switch p.Index {
		case i.Video.Index:
			if !video && (!ok || t != at || p.DTS != p.PTS || !strings.HasPrefix(p.Flags, "K")) {
				return false
			}
			video = true
		case audio.Index:
			if ok && t >= at-40 && t <= at+40 {
				sound = true
			}
		}
	}
	return video && sound
}

func (p *Peer) Inspect(ctx context.Context, ref Source) (Info, error) {
	ctx, end, err := p.begin(ctx, rand.Text())
	if err != nil {
		return Info{}, err
	}
	defer end()
	ctx, cancel := context.WithTimeout(ctx, 15*time.Second)
	defer cancel()
	src, err := p.pin(ctx, ref)
	if err != nil {
		return Info{}, err
	}
	defer p.unpin(src, false)
	return p.engine.inspect(ctx, src)
}

// Text returns an independent WebVTT track in normalized source time.
// Never run a bitmap decoder into a text encoder.
func (p *Peer) Text(ctx context.Context, ref Source, id string) ([]byte, error) {
	ctx, end, err := p.begin(ctx, rand.Text())
	if err != nil {
		return nil, err
	}
	defer end()
	ctx, cancel := context.WithTimeout(ctx, 30*time.Second)
	defer cancel()
	src, err := p.pin(ctx, ref)
	if err != nil {
		return nil, err
	}
	defer p.unpin(src, false)
	info, err := p.engine.inspect(ctx, src)
	if err != nil {
		return nil, err
	}
	t, ok := info.find("subtitle", id)
	if !ok || t.ID() != id || t.SubtitleKind() != "text" {
		return nil, ErrTrack
	}
	var data []byte
	err = p.engine.input(ctx, src, "ffmpeg", []string{"-nostdin"}, []string{"-map", "0:" + t.ID(), "-f", "webvtt", "pipe:1"}, collect(&data, maxPayload))
	if err != nil {
		return nil, err
	}
	return data, nil
}
