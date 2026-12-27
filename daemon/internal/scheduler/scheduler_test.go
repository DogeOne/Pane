package scheduler

import (
	"bytes"
	"encoding/json/v2"
	"errors"
	"strconv"
	"strings"
	"testing"
	"time"

	"pane/daemon/internal/crypto"
)

func TestPartialTransferBudgetPreservesControl(t *testing.T) {
	s := queueFor(t, 512)
	for j := 0; j <= maxAssemblies; j++ {
		raw, err := json.Marshal(Frame{Version: 1, MessageID: "x" + strconv.Itoa(j), Lane: Transfer, MaxChunkBytes: 512, ChunkCount: maxChunks, Chunk: "YQ"})
		if err != nil {
			t.Fatal(err)
		}
		err = s.Receive(raw)
		if j < maxAssemblies && err != nil || j == maxAssemblies && err != ErrFull {
			t.Fatalf("entry %d: %v", j, err)
		}
	}
	for _, m := range []Message{play("p"), ping("control")} {
		frames, err := Fragment(m, 512)
		if err != nil {
			t.Fatal(err)
		}
		for _, f := range frames {
			if err := s.Receive(f); err != nil {
				t.Fatal(err)
			}
		}
	}
	if m, ok := s.Pop(); !ok || m.Lane != Control {
		t.Fatal("control starved")
	}
	if m, ok := s.Pop(); !ok || m.Lane != Playback {
		t.Fatal("playback starved")
	}
}

func queueFor(t *testing.T, limit int) *Scheduler {
	t.Helper()
	s, err := New(Config{MaxMessageSize: limit, ControlSlots: 2, PlaybackSlots: 2, TransferSlots: 2, Low: 10, High: 50})
	if err != nil {
		t.Fatal(err)
	}
	return s
}
func ping(id string) Message {
	return Message{1, id, id, Control, []byte(`{"kind":"ping","nonce":"n","sentAt":"2026-12-27T00:00:00Z"}`)}
}
func bulk(id string, n int) Message {
	data := bytes.Repeat([]byte("x"), n)
	return Message{1, id, id, Transfer, []byte(`{"kind":"upload_chunk","uploadId":"u","offset":"0","dataBase64Url":"` + crypto.Encode(data) + `","sha256":"` + crypto.SHA256(data) + `"}`)}
}
func play(id string) Message {
	return Message{1, id, id, Playback, []byte(`{"kind":"hls_segment","sessionId":"s","segmentId":"a","dataBase64Url":"YQ"}`)}
}

func TestRFC8831FullFrameOutOfOrder(t *testing.T) {
	for _, limit := range []int{512, 16384, 65536} {
		m := bulk(strings.Repeat("m", 128), 70000)
		frames, err := Fragment(m, limit)
		if err != nil || len(frames) < 2 {
			t.Fatal(err)
		}
		s := queueFor(t, limit)
		largest := 0
		for j := len(frames) - 1; j >= 0; j-- {
			raw := frames[j]
			largest = max(largest, len(raw))
			if len(raw) > min(MaxFrame, limit) {
				t.Fatal("oversize", len(raw))
			}
			if err = s.Receive(raw); err != nil {
				t.Fatal(err)
			}
		}
		t.Logf("negotiated=%d count=%d peak=%d", limit, len(frames), largest)
		decoded, ok := s.Pop()
		if !ok || !bytes.Equal(decoded.Payload, m.Payload) || decoded.MessageID != m.MessageID {
			t.Fatal("roundtrip")
		}
		if s.Receive(frames[0]) == nil {
			t.Fatal("duplicate after completion")
		}
	}
	if _, err := Fragment(ping("m"), 50); err == nil {
		t.Fatal("impossible limit")
	}
}
func TestStrictPriorityAndWatermarks(t *testing.T) {
	s := queueFor(t, 16384)
	for _, m := range []Message{bulk("t", 50000), bulk("u", 4)} {
		if err := s.Send(m); err != nil {
			t.Fatal(err)
		}
	}
	if err := s.Send(bulk("v", 2)); err != ErrFull {
		t.Fatal(err)
	}
	next := func(n uint64, want string) {
		b, ok := s.Next(n)
		if want == "" {
			if ok {
				t.Fatal("sent while paused")
			}
			return
		}
		f, err := crypto.DecodeWire[Frame](b)
		if !ok || err != nil || f.Lane != want {
			t.Fatal(want, f.Lane, ok, err)
		}
	}
	next(0, Transfer)
	if s.Send(play("p")) != nil || s.Send(ping("c")) != nil {
		t.Fatal("no reserved space")
	}
	next(50, Control)
	next(49, "")
	next(10, Playback)
	next(10, Transfer)
	if stats := s.Stats(); stats.Pauses != 1 || stats.Resumes != 1 || stats.PeakDepth != 4 {
		t.Fatal(stats)
	}
}
func TestBidirectionalCancellation(t *testing.T) {
	for _, inbound := range []bool{true, false} {
		s := queueFor(t, 512)
		m := bulk("a", 1024)
		m.RequestID = "target"
		if err := s.Send(m); err != nil {
			t.Fatal(err)
		}
		receive := func(m Message, first bool) {
			frames, err := Fragment(m, 512)
			if err != nil {
				t.Fatal(err)
			}
			for _, raw := range frames {
				if err := s.Receive(raw); err != nil {
					t.Fatal(err)
				}
				if first {
					break
				}
			}
		}
		m.MessageID = "b"
		receive(m, false)
		m.MessageID = "d"
		receive(m, true)
		other := bulk("other", 1024)
		receive(other, true)
		cancel := Message{1, "c", "cancel", Control, []byte(`{"kind":"cancel","targetRequestId":"target"}`)}
		if inbound {
			receive(cancel, false)
			s.Pop()
		} else {
			if err := s.Send(cancel); err != nil {
				t.Fatal(err)
			}
			s.Next(0)
		}
		if _, ok := s.Pop(); ok {
			t.Fatal("stale inbound")
		}
		if _, ok := s.Next(0); ok {
			t.Fatal("stale outbound")
		}
		if len(s.assembly.partial) != 1 || s.assembly.partial["other"] == nil {
			t.Fatal("incomplete purge")
		}
		if s.Send(m) != ErrCanceled {
			t.Fatal("late replay")
		}
		late := play("late")
		late.RequestID = "target"
		frames, _ := Fragment(late, 512)
		if err := s.Receive(frames[0]); !errors.Is(err, ErrCanceled) {
			t.Fatal(err)
		}
	}
}
func TestStrictFrameValidationAndBounds(t *testing.T) {
	frames, err := Fragment(bulk("m", 1000), 512)
	if err != nil {
		t.Fatal(err)
	}
	now := time.Now()
	s := queueFor(t, 512)
	s.now = func() time.Time { return now }
	if s.Receive(frames[0]) != nil || s.Receive(frames[0]) == nil {
		t.Fatal("duplicate")
	}
	s = queueFor(t, 512)
	s.now = func() time.Time { return now }
	if s.Receive(frames[0]) != nil {
		t.Fatal("first")
	}
	now = now.Add(assemblyTTL)
	if s.Receive(frames[1]) == nil {
		t.Fatal("expired")
	}
	for _, f := range []func(*Frame){
		func(f *Frame) { f.MaxChunkBytes = 500 },
		func(f *Frame) { f.ChunkCount = 1 << 30 },
		func(f *Frame) { f.ChunkIndex = f.ChunkCount },
		func(f *Frame) { f.Chunk = "=" },
		func(f *Frame) { f.Lane = "other" },
		func(f *Frame) { f.Version = 2 },
		func(f *Frame) { f.ChunkCount = 1; f.Chunk = crypto.Encode([]byte("{}")) },
	} {
		frame, _ := crypto.DecodeWire[Frame](frames[0])
		f(&frame)
		raw, _ := json.Marshal(frame)
		if queueFor(t, 512).Receive(raw) == nil {
			t.Fatal("invalid accepted")
		}
	}
	for _, alter := range []func(*Frame){func(f *Frame) { f.Lane = Control }, func(f *Frame) { f.ChunkCount++ }} {
		s := queueFor(t, 512)
		s.Receive(frames[0])
		f, _ := crypto.DecodeWire[Frame](frames[1])
		alter(&f)
		raw, _ := json.Marshal(f)
		if s.Receive(raw) == nil {
			t.Fatal("inconsistent frame")
		}
	}
	p, _ := Fragment(ping("x"), 512)
	f, _ := crypto.DecodeWire[Frame](p[0])
	f.MessageID = "wrong"
	raw, _ := json.Marshal(f)
	if s.Receive(raw) == nil {
		t.Fatal("mismatched inner")
	}
	if s.Receive(bytes.Repeat([]byte(" "), 513)) == nil {
		t.Fatal("oversize")
	}
}
func TestEnvelopeValidationAndHTTP2(t *testing.T) {
	s, _ := New(Config{HTTP2: true, High: 20, ControlSlots: 1, PlaybackSlots: 1, TransferSlots: 1})
	for _, m := range []Message{ping("x"), play("p"), bulk("t", 20000)} {
		if err := s.Send(m); err != nil {
			t.Fatal(err)
		}
		raw, ok := s.Next(0)
		if !ok || s.Receive(raw) != nil {
			t.Fatal("HTTP/2 roundtrip")
		}
		m.Lane = map[string]string{Control: Playback, Playback: Transfer, Transfer: Control}[m.Lane]
		if s.Send(m) == nil {
			t.Fatal("wrong lane")
		}
	}
	for _, lane := range []string{Control, Playback, Transfer} {
		if m, ok := s.Pop(); !ok || m.Lane != lane {
			t.Fatal("inbound priority")
		}
	}
	for _, bad := range []string{`{"kind":"ping"}`, `{"kind":"cancel","targetRequestId":"x","extra":false}`, `{"kind":"cancel","kind":"cancel","targetRequestId":"x"}`} {
		m := ping("x")
		m.Payload = []byte(bad)
		if s.Send(m) == nil {
			t.Fatal(bad)
		}
	}
}
