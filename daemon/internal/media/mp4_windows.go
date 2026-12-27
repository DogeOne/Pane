package media

import (
	"bufio"
	"bytes"
	"encoding/binary"
	"io"
	"math"

	"pane/daemon/internal/crypto"
)

var be = binary.BigEndian

// This parser accepts our muxer's deliberately narrow output profile. No
// searching for fourcc strings inside compressed samples. Bound allocations
// before reading payloads, including 64-bit extended-size boxes.
func box(r io.Reader, limit int) (name string, raw, payload []byte, err error) {
	return readBox(r, limit, false)
}

func readBox(r io.Reader, limit int, terminal bool) (name string, raw, payload []byte, err error) {
	var head [16]byte
	if _, err = io.ReadFull(r, head[:8]); err != nil {
		return
	}
	size := uint64(be.Uint32(head[:4]))
	header := 8
	if size == 0 && terminal && string(head[4:8]) == "mdat" {
		if limit <= 8 {
			err = ErrMedia
			return
		}
		payload, err = io.ReadAll(io.LimitReader(r, int64(limit)-8+1))
		if err != nil || len(payload) == 0 || len(payload) > limit-8 {
			return "", nil, nil, ErrMedia
		}
		return "mdat", append(head[:8:8], payload...), payload, nil
	}
	if size == 1 {
		if _, err = io.ReadFull(r, head[8:]); err != nil {
			return
		}
		size = be.Uint64(head[8:])
		header = 16
	}
	if limit < header || size < uint64(header) || size > uint64(limit) {
		err = ErrMedia
		return
	}
	name = string(head[4:8])
	raw = make([]byte, int(size))
	copy(raw, head[:header])
	payload = raw[header:]
	_, err = io.ReadFull(r, payload)
	return
}

func child(data []byte, name string) []byte {
	r := bytes.NewReader(data)
	for r.Len() > 0 {
		kind, _, payload, err := box(r, r.Len())
		if err != nil {
			return nil
		}
		if kind == name {
			return payload
		}
	}
	return nil
}

func pair(r io.Reader, first, second string) (raw, left, right []byte, err error) {
	name, a, left, err := box(r, maxPayload)
	if err != nil || name != first || len(left) == 0 {
		return nil, nil, nil, ErrMedia
	}
	name, b, right, err := readBox(r, maxPayload-len(a), first == "moof" && second == "mdat")
	if err != nil || name != second || len(right) == 0 {
		return nil, nil, nil, ErrMedia
	}
	return append(a, b...), left, right, nil
}

// Our muxer writes a 1 kHz movie clock. Each track has its own clock,
// decode origin and edit list (including empty video edits and AAC priming).
type trackTime struct {
	video              bool
	scale              int64
	emptyMS, mediaTime int64
}

func (t trackTime) ms(ticks int64) int64 {
	return t.emptyMS + int64(math.Round(float64(ticks-t.mediaTime)*1000/float64(t.scale)))
}

func trackTimes(moov []byte) (map[uint32]trackTime, error) {
	result := make(map[uint32]trackTime)
	r := bytes.NewReader(moov)
	for r.Len() > 0 {
		name, _, trak, err := box(r, r.Len())
		if err != nil {
			return nil, ErrMedia
		}
		if name != "trak" {
			continue
		}
		mdia := child(trak, "mdia")
		handler := child(mdia, "hdlr")
		if len(handler) < 12 {
			return nil, ErrMedia
		}
		t := trackTime{video: string(handler[8:12]) == "vide"}
		// The track ID and media timescale follow the two creation times.
		field := func(data []byte) uint32 {
			if len(data) < 16 {
				return 0
			}
			if data[0] == 0 {
				return be.Uint32(data[12:])
			}
			if data[0] == 1 && len(data) >= 24 {
				return be.Uint32(data[20:])
			}
			return 0
		}
		id := field(child(trak, "tkhd"))
		t.scale = int64(field(child(mdia, "mdhd")))
		if id == 0 || t.scale == 0 {
			return nil, ErrMedia
		}
		if elst := child(child(trak, "edts"), "elst"); elst != nil {
			edit := fields{data: elst}
			version, count := edit.word()>>24, edit.word()
			if count < 1 || count > 2 || version > 1 {
				return nil, ErrMedia
			}
			for range count {
				var duration, offset int64
				if version == 1 {
					duration = int64(edit.word())<<32 | int64(edit.word())
					offset = int64(edit.word())<<32 | int64(edit.word())
				} else {
					duration = int64(edit.word())
					offset = int64(int32(edit.word()))
				}
				if edit.word() != 0x10000 || edit.failed {
					return nil, ErrMedia
				}
				if offset == -1 {
					t.emptyMS += duration
				} else {
					t.mediaTime = offset
				}
			}
		}
		result[id] = t
	}
	return result, nil
}

type fields struct {
	data   []byte
	failed bool
}

func (f *fields) word() uint32 {
	if len(f.data) < 4 {
		f.failed = true
		return 0
	}
	v := be.Uint32(f.data)
	f.data = f.data[4:]
	return v
}

// No composition offsets or interleaved runs in this muxing profile.
func trackSpan(traf []byte, clock trackTime) (int64, int64, error) {
	tfhd := fields{data: child(traf, "tfhd")}
	flags := tfhd.word()
	tfhd.word() // track ID
	if flags&1 != 0 {
		tfhd.word()
		tfhd.word()
	}
	if flags&2 != 0 {
		tfhd.word()
	}
	var duration uint32
	if flags&8 != 0 {
		duration = tfhd.word()
	}
	tfdt := fields{data: child(traf, "tfdt")}
	version := tfdt.word() >> 24
	start := uint64(tfdt.word())
	if version == 1 {
		start = start<<32 | uint64(tfdt.word())
	}
	if tfhd.failed || tfdt.failed || version > 1 || start > math.MaxInt64/2 {
		return 0, 0, ErrMedia
	}
	run := fields{data: child(traf, "trun")}
	flags = run.word()
	count := run.word()
	if count == 0 || count > 1<<20 {
		return 0, 0, ErrMedia
	}
	if flags&1 != 0 {
		run.word()
	}
	if flags&4 != 0 {
		run.word()
	}
	end := start
	for range count {
		if flags&0x100 != 0 {
			duration = run.word()
		}
		if flags&0x200 != 0 {
			run.word()
		}
		if flags&0x400 != 0 {
			run.word()
		}
		if flags&0x800 != 0 && run.word() != 0 {
			return 0, 0, ErrMedia
		}
		if run.failed || duration == 0 {
			return 0, 0, ErrMedia
		}
		end += uint64(duration)
	}
	return clock.ms(int64(start)), clock.ms(int64(end)), nil
}

// Keep segment starts on the video random-access point. The presentation
// window covers every delivered track, including audio beyond the last frame.
func fragmentSpan(moof []byte, clocks map[uint32]trackTime, first bool) (int64, int64, error) {
	r := bytes.NewReader(moof)
	var start, end int64
	video, seen := false, false
	for r.Len() > 0 {
		name, _, traf, err := box(r, r.Len())
		if err != nil {
			return 0, 0, ErrMedia
		}
		if name != "traf" {
			continue
		}
		tfhd := child(traf, "tfhd")
		if len(tfhd) < 8 {
			return 0, 0, ErrMedia
		}
		clock, ok := clocks[be.Uint32(tfhd[4:])]
		if !ok {
			return 0, 0, ErrMedia
		}
		a, b, err := trackSpan(traf, clock)
		if err != nil {
			return 0, 0, err
		}
		if clock.video || !seen {
			start = a
		}
		video = video || clock.video
		seen = true
		end = max(end, b)
	}
	if !seen || first && !video || end <= start {
		return 0, 0, ErrMedia
	}
	return start, end, nil
}

type fragment struct {
	data       []byte
	start, end int64
	last       bool
}

func (s *session) readMP4(input io.Reader) error {
	r := bufio.NewReader(input)
	init, _, moov, err := pair(r, "ftyp", "moov")
	if err != nil {
		return err
	}
	clocks, err := trackTimes(moov)
	if err != nil {
		return err
	}
	for {
		data, moof, _, err := pair(r, "moof", "mdat")
		if err != nil {
			return err
		}
		start, end, err := fragmentSpan(moof, clocks, init != nil)
		if err != nil {
			return err
		}
		if init != nil {
			if !s.validFirst(start) {
				return ErrMedia
			}
			s.publish(FMP4Segment{"fmp4_segment", s.id, 0, "init", false, s.timeline, crypto.Encode(init)})
			init = nil
		}
		base := s.req.Target
		frame := fragment{data, base + start, base + end, false}
		// Look ahead only to the next box header. The last frame is withheld
		// until the job exits successfully, preventing false EOS on failure.
		if _, err = r.Peek(1); err == io.EOF {
			frame.last = true
			s.final = frame
			return nil
		} else if err != nil {
			return ErrMedia
		}
		if err := s.send(frame); err != nil {
			return err
		}
	}
}
