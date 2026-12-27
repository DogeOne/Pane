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
	var head [16]byte
	if _, err = io.ReadFull(r, head[:8]); err != nil {
		return
	}
	size := uint64(be.Uint32(head[:4]))
	header := 8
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
	name, b, right, err := box(r, maxPayload-len(a))
	if err != nil || name != second || len(right) == 0 {
		return nil, nil, nil, ErrMedia
	}
	return append(a, b...), left, right, nil
}

// FFmpeg maps video first, with no B frames, 90 kHz track and 1 kHz movie.
// delay_moov preserves the first actual video PTS in an empty edit. Ignoring
// it loses the gap to the first frame on an arbitrary (especially VFR) seek.
func videoEdit(moov []byte) (int64, error) {
	track := child(moov, "trak")
	mdia := child(track, "mdia")
	handler := child(mdia, "hdlr")
	if len(handler) < 12 || string(handler[8:12]) != "vide" {
		return 0, ErrMedia
	}
	edit := child(child(track, "edts"), "elst")
	if edit == nil {
		return 0, nil
	}
	if len(edit) < 20 || edit[0] != 0 || be.Uint32(edit[4:]) < 1 {
		return 0, ErrMedia
	}
	if be.Uint32(edit[12:]) == math.MaxUint32 {
		return int64(be.Uint32(edit[8:])), nil
	}
	return -int64(be.Uint32(edit[12:])) / 90, nil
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

// Read the actual video decode base and sample durations. Only one trun per
// track is produced with frag_interleave=0. Refuse unplanned composition
// offsets (copy requires no reordering). Durations are rounded at endpoints.
func videoSpan(moof []byte) (int64, int64, error) {
	traf := child(moof, "traf")
	tfhd := fields{data: child(traf, "tfhd")}
	flags := tfhd.word()
	if tfhd.word() != 1 {
		return 0, 0, ErrMedia
	}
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
	return (int64(start) + 45) / 90, (int64(end) + 45) / 90, nil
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
	edit, err := videoEdit(moov)
	if err != nil {
		return err
	}
	for {
		data, moof, _, err := pair(r, "moof", "mdat")
		if err != nil {
			return err
		}
		start, end, err := videoSpan(moof)
		if err != nil {
			return err
		}
		if init != nil {
			if s.encoder == "copy" && start+edit != 0 {
				return ErrMedia
			}
			s.publish(FMP4Segment{"fmp4_segment", s.id, 0, "init", false, s.timeline, crypto.Encode(init)})
			init = nil
		}
		base := s.req.Target + edit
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
