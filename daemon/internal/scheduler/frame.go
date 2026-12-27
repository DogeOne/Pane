package scheduler

import (
	"bytes"
	"encoding/base64"
	"encoding/json/jsontext"
	"encoding/json/v2"
	"time"

	"pane/daemon/internal/crypto"
)

func Fragment(m Message, negotiated int) ([][]byte, error) {
	data, err := Encode(m)
	if err != nil {
		return nil, err
	}
	return fragment(m, data, min(negotiated, MaxFrame))
}

// The header is all ASCII, and raw base64url never needs JSON escaping.
// Recalculate capacity whenever the largest index or count grows a digit.
func fragment(m Message, data []byte, limit int) ([][]byte, error) {
	f := Frame{Version: 1, Lane: m.Lane, MessageID: m.MessageID, MaxChunkBytes: limit, ChunkCount: 1}
	var capacity int
	for {
		f.ChunkIndex = f.ChunkCount - 1
		header, err := json.Marshal(f)
		if err != nil || len(header) >= limit {
			return nil, ErrFrame
		}
		capacity = base64.RawURLEncoding.DecodedLen(limit - len(header))
		if capacity < 1 {
			return nil, ErrFrame
		}
		n := (len(data) + capacity - 1) / capacity
		if n > maxChunks {
			return nil, ErrFrame
		}
		if n == f.ChunkCount {
			break
		}
		f.ChunkCount = n
	}
	frames := make([][]byte, f.ChunkCount)
	for j := range frames {
		size := min(len(data), capacity)
		f.ChunkIndex = j
		f.Chunk = crypto.Encode(data[:size])
		data = data[size:]
		frame, err := json.Marshal(f)
		if err != nil || len(frame) > limit {
			return nil, ErrFrame
		}
		frames[j] = frame
	}
	return frames, nil
}

const (
	assemblyTTL     = 15 * time.Second
	maxAssemblies   = 32
	maxPartialBytes = 2 * MaxMessage
	maxRecent       = 32768
)

type assembly struct {
	lane, request string
	count, size   int
	expires       time.Time
	parts         map[int][]byte
}
type assembler struct {
	partial map[string]*assembly
	recent  map[string]recentMessage
	expiry  [3][]string
	used    [3]int
	active  [3]int
	second  int64
	headers [3]int
}

type recentMessage struct {
	until    time.Time
	canceled bool
}

func (a *assembler) drop(id string, now time.Time, canceled bool) {
	p := a.partial[id]
	if p == nil {
		return
	}
	delete(a.partial, id)
	k := laneIndex(p.lane)
	a.used[k] -= p.size
	a.active[k]--
	a.recent[id] = recentMessage{now.Add(assemblyTTL), canceled}
	a.expiry[k] = append(a.expiry[k], id)
}

func (a *assembler) sweep(now time.Time) {
	for id, p := range a.partial {
		if !now.Before(p.expires) {
			a.drop(id, now, false)
		}
	}
	for k, ids := range a.expiry {
		for len(ids) > 0 && !now.Before(a.recent[ids[0]].until) {
			delete(a.recent, ids[0])
			ids = ids[1:]
		}
		a.expiry[k] = ids
	}
	if now.Unix() != a.second {
		a.second = now.Unix()
		a.headers = [3]int{}
	}
}

// The frame schema has no requestId. Read the inner header as soon as its
// contiguous prefix is available. Unknown IDs remain subject to the same
// assembly budget and expiry. enqueue checks the validated envelope again.
func (p *assembly) requestID() string {
	if p.request != "" {
		return p.request
	}
	var buf bytes.Buffer
	for j := 0; len(p.parts[j]) > 0 && buf.Len() < 1024; j++ {
		buf.Write(p.parts[j])
	}
	dec := jsontext.NewDecoder(&buf)
	if t, err := dec.ReadToken(); err != nil || t.Kind() != '{' {
		return ""
	}
	for {
		key, err := dec.ReadToken()
		if err != nil || key.Kind() != '"' {
			return ""
		}
		if key.String() == "requestId" {
			value, err := dec.ReadToken()
			if err == nil && value.Kind() == '"' {
				p.request = value.String()
			}
			return p.request
		}
		if dec.SkipValue() != nil {
			return ""
		}
	}
}

type assembled struct {
	raw      []byte
	id, lane string
}

func (a *assembler) accept(data []byte, limit int, now time.Time, canceled map[string]bool) (*assembled, error) {
	if len(data) > limit {
		return nil, ErrFrame
	}
	f, err := crypto.DecodeWire[Frame](data)
	k := laneIndex(f.Lane)
	if err != nil || f.Version != 1 || !crypto.ValidID(f.MessageID) || k < 0 ||
		f.MaxChunkBytes != limit || f.ChunkCount < 1 || f.ChunkCount > maxChunks ||
		f.ChunkIndex < 0 || f.ChunkIndex >= f.ChunkCount {
		return nil, ErrFrame
	}
	a.sweep(now)
	a.headers[k]++
	if a.headers[k] > 8192 {
		return nil, ErrFull
	}
	part, err := crypto.Decode(f.Chunk)
	if err != nil {
		return nil, ErrFrame
	}
	id := f.MessageID
	if last, seen := a.recent[id]; seen {
		if last.canceled {
			return nil, ErrCanceled
		}
		return nil, ErrFrame
	}
	p := a.partial[id]
	if p == nil {
		if a.active[k] >= maxAssemblies || len(a.expiry[k])+a.active[k] >= maxRecent {
			return nil, ErrFull
		}
		p = &assembly{lane: f.Lane, count: f.ChunkCount, expires: now.Add(assemblyTTL), parts: map[int][]byte{}}
		a.partial[id] = p
		a.active[k]++
	}
	if p.count != f.ChunkCount || p.lane != f.Lane || p.parts[f.ChunkIndex] != nil || p.size+len(part) > MaxMessage || a.used[k]+len(part) > maxPartialBytes {
		a.drop(id, now, false)
		return nil, ErrFrame
	}
	p.parts[f.ChunkIndex] = part
	p.size += len(part)
	a.used[k] += len(part)
	if len(canceled) > 0 && canceled[p.requestID()] {
		a.drop(id, now, true)
		return nil, ErrCanceled
	}
	if len(p.parts) != p.count {
		return nil, nil
	}
	a.drop(id, now, false)
	raw := make([]byte, 0, p.size)
	for j := range p.count {
		raw = append(raw, p.parts[j]...)
	}
	return &assembled{raw, id, p.lane}, nil
}
