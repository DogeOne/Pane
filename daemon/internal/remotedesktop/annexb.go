package remotedesktop

import (
	"bytes"
	"encoding/binary"
	"errors"
	"io"
	"sync"
)

const (
	FlagKeyframe = 1
	FlagConfig   = 2
	MaxPayload   = 2 << 20
	headerSize   = 13
)

var (
	errFrame  = errors.New("invalid H.264 frame")
	startCode = []byte{0, 0, 0, 1}
)

type Frame struct {
	Payload []byte
	Flags   byte
	PTSUs   uint64
}

func validHeader(size uint32, flags byte) bool {
	if size == 0 {
		return flags == 0
	}
	return size <= MaxPayload && flags & ^byte(FlagKeyframe|FlagConfig) == 0
}

func WritePacket(w io.Writer, f Frame) error {
	n := len(f.Payload)
	if n > MaxPayload || !validHeader(uint32(n), f.Flags) || n > 0 && !bytes.HasPrefix(f.Payload, startCode) {
		return errFrame
	}
	var h [headerSize]byte
	binary.BigEndian.PutUint32(h[:4], uint32(n))
	h[4] = f.Flags
	binary.BigEndian.PutUint64(h[5:], f.PTSUs)
	for _, b := range [][]byte{h[:], f.Payload} {
		if len(b) == 0 {
			continue
		}
		if n, err := w.Write(b); err != nil {
			return err
		} else if n != len(b) {
			return io.ErrShortWrite
		}
	}
	return nil
}

func ReadPacket(r io.Reader) (Frame, error) {
	var h [headerSize]byte
	if _, err := io.ReadFull(r, h[:]); err != nil {
		return Frame{}, err
	}
	n := binary.BigEndian.Uint32(h[:4])
	if !validHeader(n, h[4]) {
		return Frame{}, errFrame
	}
	f := Frame{Flags: h[4], PTSUs: binary.BigEndian.Uint64(h[5:])}
	if n != 0 {
		f.Payload = make([]byte, n)
		if _, err := io.ReadFull(r, f.Payload); err != nil {
			return Frame{}, err
		}
		if !bytes.HasPrefix(f.Payload, startCode) {
			return Frame{}, errFrame
		}
	}
	return f, nil
}

type accessUnit struct {
	sps, pps      []byte
	configChanged bool
	frame         Frame
	vcl           bool
}

func (a *accessUnit) appendNAL(nal []byte) error {
	if len(nal) == 0 {
		return errFrame
	}
	typ := nal[0] & 31
	switch typ {
	case 7:
		a.sps = bytes.Clone(nal)
		a.configChanged = true
		return nil
	case 8:
		a.pps = bytes.Clone(nal)
		a.configChanged = true
		return nil
	case 1, 5:
		if len(nal) < 2 {
			return errFrame
		}
		if !a.vcl && (typ == 5 || a.configChanged) {
			if len(a.sps) == 0 || len(a.pps) == 0 {
				return errFrame
			}
			a.configChanged = false
			if typ == 5 {
				a.frame.Flags = FlagKeyframe
			}
			for _, config := range [][]byte{a.sps, a.pps} {
				if err := a.appendBytes(config); err != nil {
					return err
				}
			}
		}
		a.vcl = true
	}
	return a.appendBytes(nal)
}

func (a *accessUnit) appendBytes(nal []byte) error {
	if len(a.frame.Payload)+4+len(nal) > MaxPayload {
		return errFrame
	}
	a.frame.Payload = append(a.frame.Payload, startCode...)
	a.frame.Payload = append(a.frame.Payload, nal...)
	return nil
}

// Baseline encoders may emit several slices per picture. first_mb_in_slice
// is an unsigned Exp-Golomb value, whose first bit is 1 exactly for zero.
func startsPicture(nal []byte) bool {
	switch nal[0] & 31 {
	case 1, 5:
		return nal[1]&0x80 != 0
	case 6, 7, 8, 9:
		return true
	}
	return false
}

// SplitAnnexB inspects the next NAL's first two bytes as soon as they
// arrive, so delivering a complete picture never waits for a second full
// picture. Both three- and four-byte start codes work across read boundaries.
func SplitAnnexB(r io.Reader, emit func(Frame) error) error {
	var au accessUnit
	flush := func() error {
		if !au.vcl {
			return nil
		}
		f := au.frame
		au.frame = Frame{}
		au.vcl = false
		return emit(f)
	}
	var pending []byte
	buf := make([]byte, 32<<10)
	started := false
	scan := 0
	for {
		n, err := r.Read(buf)
		pending = append(pending, buf[:n]...)
		for {
			if au.vcl && len(pending) >= 2 && startsPicture(pending) {
				if err := flush(); err != nil {
					return err
				}
			}
			i := bytes.Index(pending[scan:], startCode[1:])
			if i < 0 {
				break
			}
			i += scan
			nal := bytes.TrimRight(pending[:i], "\x00")
			if started {
				if err := au.appendNAL(nal); err != nil {
					return err
				}
			} else if len(nal) > 0 {
				return errFrame
			}
			started = true
			pending = pending[i+3:]
			scan = 0
		}
		if len(pending) > MaxPayload {
			return errFrame
		}
		if err != nil {
			if err != io.EOF {
				return err
			}
			if !started {
				return errFrame
			}
			if err := au.appendNAL(bytes.TrimRight(pending, "\x00")); err != nil {
				return err
			}
			return flush()
		}
		scan = max(0, len(pending)-2)
	}
}

// Only the capture producer touches waitingForIDR. Every IDR from
// SplitAnnexB carries its own SPS and PPS, so it can start a new chain.
type frameQueue struct {
	mu            sync.Mutex
	frames        []Frame
	ready         chan struct{}
	waitingForIDR bool
}

func newFrameQueue() *frameQueue {
	return &frameQueue{ready: make(chan struct{}, 1), frames: make([]Frame, 0, 3), waitingForIDR: true}
}

func (q *frameQueue) notify() {
	select {
	case q.ready <- struct{}{}:
	default:
	}
}

func (q *frameQueue) enqueue(f Frame) bool {
	key := f.Flags&FlagKeyframe != 0
	if q.waitingForIDR && !key {
		return false
	}
	q.waitingForIDR = false
	// Eviction must be atomic with respect to the consumer. Otherwise
	// it could take a P frame while we remove its predecessor.
	q.mu.Lock()
	defer q.mu.Unlock()
	if len(q.frames) == cap(q.frames) {
		var latest Frame
		for _, prev := range q.frames {
			if prev.Flags&FlagKeyframe != 0 {
				latest = prev
			}
		}
		clear(q.frames)
		q.frames = q.frames[:0]
		if !key {
			q.waitingForIDR = true
			if latest.Flags&FlagKeyframe != 0 {
				q.frames = append(q.frames, latest)
				q.notify()
			}
			return false
		}
	}
	q.frames = append(q.frames, f)
	q.notify()
	return true
}

func (q *frameQueue) next() (Frame, bool) {
	q.mu.Lock()
	defer q.mu.Unlock()
	if len(q.frames) == 0 {
		return Frame{}, false
	} // stale notification after eviction
	f := q.frames[0]
	n := copy(q.frames, q.frames[1:])
	q.frames[n] = Frame{}
	q.frames = q.frames[:n]
	if n > 0 {
		q.notify()
	}
	return f, true
}
