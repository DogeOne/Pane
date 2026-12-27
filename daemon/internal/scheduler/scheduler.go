package scheduler

import (
	"errors"
	"slices"
	"sync"
	"time"

	"pane/daemon/internal/crypto"
)

type Config struct {
	// One message per HTTP/2 body. For DataChannel set the actual negotiated maximum.
	HTTP2                                      bool
	MaxMessageSize                             int
	ControlSlots, PlaybackSlots, TransferSlots int
	Low, High                                  uint64
}
type Stats struct {
	PeakDepth     int `json:"peakDepth"`
	MaxFrameBytes int `json:"maxFrameBytes"`
	Pauses        int `json:"pauses"`
	Resumes       int `json:"resumes"`
	Purged        int `json:"purged"`
}

func laneIndex(s string) int {
	switch s {
	case Control:
		return 0
	case Playback:
		return 1
	case Transfer:
		return 2
	}
	return -1
}

type batch struct {
	request string
	frames  [][]byte
	size    int
}
type queue struct {
	out                      []batch
	in                       []Message
	sentBytes, receivedBytes int
	slots                    int
}

type Scheduler struct {
	mu       sync.Mutex
	config   Config
	queues   [3]queue
	paused   bool
	stats    Stats
	canceled map[string]bool
	assembly assembler
	now      func() time.Time
}

func New(c Config) (*Scheduler, error) {
	c.MaxMessageSize = min(c.MaxMessageSize, MaxFrame)
	if c.High == 0 || c.Low >= c.High || c.ControlSlots < 1 || c.PlaybackSlots < 1 || c.TransferSlots < 1 {
		return nil, errors.New("invalid scheduler configuration")
	}
	if !c.HTTP2 {
		if _, err := fragment(Message{MessageID: "m", Lane: Control}, []byte("x"), c.MaxMessageSize); err != nil {
			return nil, err
		}
	}
	s := &Scheduler{config: c, canceled: map[string]bool{}, now: time.Now}
	s.queues[0].slots = c.ControlSlots
	s.queues[1].slots = c.PlaybackSlots
	s.queues[2].slots = c.TransferSlots
	s.assembly = assembler{partial: make(map[string]*assembly), recent: make(map[string]recentMessage)}
	return s, nil
}

func (s *Scheduler) Stats() Stats {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.stats
}
func (s *Scheduler) depth() {
	n := 0
	for j := range s.queues {
		q := &s.queues[j]
		n += len(q.out) + len(q.in)
	}
	s.stats.PeakDepth = max(s.stats.PeakDepth, n)
}

// Limit the cancellation history per authenticated session. At saturation
// fail closed and reconnect, rather than forgetting a canceled request ID.
func (s *Scheduler) cancel(id string) error {
	if id == "" {
		return nil
	}
	if len(s.canceled) >= maxRecent {
		return ErrFull
	}
	for j := range s.queues {
		q := &s.queues[j]
		q.out = slices.DeleteFunc(q.out, func(b batch) bool {
			if b.request != id {
				return false
			}
			s.stats.Purged += len(b.frames)
			q.sentBytes -= b.size
			return true
		})
		q.in = slices.DeleteFunc(q.in, func(m Message) bool {
			if m.RequestID != id {
				return false
			}
			s.stats.Purged++
			q.receivedBytes -= len(m.Payload)
			return true
		})
	}
	for key, p := range s.assembly.partial {
		if p.requestID() == id {
			s.stats.Purged += len(p.parts)
			s.assembly.drop(key, s.now(), true)
		}
	}
	s.canceled[id] = true
	return nil
}

// Account for the space a successful cancel will release in this lane.
// Admission and mutation both run under the same scheduler lock.
func (q *queue) fitsOutbound(size int, target string) bool {
	n, used := len(q.out), q.sentBytes
	if target != "" {
		for _, b := range q.out {
			if b.request == target {
				n--
				used -= b.size
			}
		}
	}
	return n < q.slots && used+size <= 4*MaxMessage
}

func (s *Scheduler) Cancel(target string) error {
	if !crypto.ValidID(target) {
		return crypto.ErrWire
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.cancel(target)
}
func (s *Scheduler) enqueue(m Message, frames [][]byte) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if len(s.canceled) >= maxRecent {
		return ErrFull
	}
	if s.canceled[m.RequestID] {
		return ErrCanceled
	}
	q := &s.queues[laneIndex(m.Lane)]
	target := m.cancelTarget()
	size := 0
	if frames != nil {
		for _, f := range frames {
			size += len(f)
		}
		if !q.fitsOutbound(size, target) {
			return ErrFull
		}
	}
	if err := s.cancel(target); err != nil {
		return err
	}
	if frames == nil {
		if len(q.in) >= q.slots || q.receivedBytes+len(m.Payload) > 2*MaxMessage {
			return ErrFull
		}
		q.in = append(q.in, m)
		q.receivedBytes += len(m.Payload)
	} else {
		q.out = append(q.out, batch{m.RequestID, frames, size})
		q.sentBytes += size
	}
	s.depth()
	return nil
}

// Send queues one complete message or none of it. Separate budgets reserve
// room for control and playback even under continuous bulk admission.
func (s *Scheduler) Send(m Message) error {
	raw, err := Encode(m)
	if err != nil {
		return err
	}
	frames := [][]byte{raw}
	if !s.config.HTTP2 {
		frames, err = fragment(m, raw, s.config.MaxMessageSize)
		if err != nil {
			return err
		}
	}
	return s.enqueue(m, frames)
}

// Receive consumes one complete transport unit. An incomplete message never
// reaches the priority queues. Validate the reassembled envelope outside
// the lock so concurrent cancellation can take effect during validation.
func (s *Scheduler) Receive(data []byte) error {
	var completed *assembled
	var err error
	if !s.config.HTTP2 {
		s.mu.Lock()
		completed, err = s.assembly.accept(data, s.config.MaxMessageSize, s.now(), s.canceled)
		s.mu.Unlock()
		if err != nil || completed == nil {
			return err
		}
		data = completed.raw
	}
	m, err := Decode(data)
	if err != nil {
		return err
	}
	if completed != nil && (m.Lane != completed.lane || m.MessageID != completed.id) {
		return ErrFrame
	}
	return s.enqueue(m, nil)
}

func (s *Scheduler) Pop() (Message, bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	for j := range s.queues {
		q := &s.queues[j]
		if len(q.in) == 0 {
			continue
		}
		m := q.in[0]
		q.receivedBytes -= len(m.Payload)
		q.in[0] = Message{}
		q.in = q.in[1:]
		return m, true
	}
	return Message{}, false
}

// Next reevaluates priority at each frame boundary. Feed both actual
// bufferedAmount and low-water callbacks to the sending loop.
func (s *Scheduler) Next(buffered uint64) ([]byte, bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if !s.paused && buffered >= s.config.High {
		s.paused = true
		s.stats.Pauses++
	}
	if s.paused && buffered <= s.config.Low {
		s.paused = false
		s.stats.Resumes++
	}
	for j := range s.queues {
		if j > 0 && s.paused {
			break
		}
		q := &s.queues[j]
		if len(q.out) == 0 {
			continue
		}
		b := &q.out[0]
		frame := b.frames[0]
		b.frames[0] = nil
		b.frames = b.frames[1:]
		b.size -= len(frame)
		q.sentBytes -= len(frame)
		if len(b.frames) == 0 {
			q.out[0] = batch{}
			q.out = q.out[1:]
		}
		if !s.config.HTTP2 {
			s.stats.MaxFrameBytes = max(s.stats.MaxFrameBytes, len(frame))
		}
		return frame, true
	}
	return nil, false
}
