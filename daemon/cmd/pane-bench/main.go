// pane-bench measures the same scheduled synthetic traffic over two local
// transports. It neither starts paned nor uses real shares, peers or relays.
package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"os"
	"slices"
	"strconv"
	"sync"
	"sync/atomic"
	"time"

	"pane/daemon/internal/crypto"
	"pane/daemon/internal/scheduler"
)

const (
	chunkBytes = 12 << 10
	low        = 4 << 10
	high       = 16 << 10
)

type result struct {
	Transport string  `json:"transport"`
	Duration  float64 `json:"durationSeconds"`
	Samples   int     `json:"controlSamples"`
	P50       float64 `json:"controlP50Ms"`
	P95       float64 `json:"controlP95Ms"`
	Max       float64 `json:"controlMaxMs"`
	Playback  float64 `json:"playbackMbps"`
	Transfer  float64 `json:"transferMbps"`
	Cancels   int     `json:"cancelSamples"`
	CancelP95 float64 `json:"cancelFlushP95Ms"`
	CancelMax float64 `json:"cancelFlushMaxMs"`
	LowEvents int64   `json:"lowWaterEvents"`
	scheduler.Stats
}

type benchmark struct {
	ctx            context.Context
	tx, rx         *scheduler.Scheduler
	wake           chan struct{}
	failure        chan error
	lowEvents      atomic.Int64
	playback, bulk atomic.Int64
	remote         sync.Mutex
	mu             sync.Mutex
	sent           map[string]time.Time
	pings, cancels []time.Duration
}

func (b *benchmark) signal() {
	select {
	case b.wake <- struct{}{}:
	default:
	}
}
func (b *benchmark) lowWater() { b.lowEvents.Add(1); b.signal() }
func (b *benchmark) fail(err error) {
	if err == nil || b.ctx.Err() != nil {
		return
	}
	select {
	case b.failure <- err:
	default:
	}
}
func (b *benchmark) enqueue(m scheduler.Message) bool {
	if m.Lane == scheduler.Control {
		b.mu.Lock()
		b.sent[m.RequestID] = time.Now()
		b.mu.Unlock()
	}
	if err := b.tx.Send(m); err != nil {
		if m.Lane == scheduler.Control || !errors.Is(err, scheduler.ErrFull) {
			b.fail(err)
		}
		return false
	}
	b.signal()
	return true
}

func (b *benchmark) receipt(id string, cancel bool) {
	b.mu.Lock()
	defer b.mu.Unlock()
	if start, ok := b.sent[id]; ok {
		elapsed := time.Since(start)
		delete(b.sent, id)
		if cancel {
			b.cancels = append(b.cancels, elapsed)
		} else {
			b.pings = append(b.pings, elapsed)
		}
	}
}

// receive is the far end. Count useful, fully reassembled payload only.
// A cancel sample ends after both the sender and receiver have purged it.
func (b *benchmark) receive(raw []byte) ([]byte, error) {
	b.remote.Lock()
	defer b.remote.Unlock()
	if err := b.rx.Receive(raw); err != nil {
		if errors.Is(err, scheduler.ErrCanceled) {
			return nil, nil
		}
		return nil, err
	}
	m, ok := b.rx.Pop()
	if !ok {
		return nil, nil
	}
	switch m.Lane {
	case scheduler.Playback:
		b.playback.Add(chunkBytes)
	case scheduler.Transfer:
		b.bulk.Add(chunkBytes)
	case scheduler.Control:
		var p struct{ Kind, Nonce, SentAt string }
		if err := json.Unmarshal(m.Payload, &p); err != nil {
			return nil, err
		}
		if p.Kind == "cancel" {
			b.receipt(m.RequestID, true)
			return nil, nil
		}
		payload, _ := json.Marshal(map[string]string{"kind": "pong", "nonce": p.Nonce, "sentAt": p.SentAt, "receivedAt": time.Now().UTC().Format(time.RFC3339Nano)})
		if err := b.rx.Send(scheduler.Message{Version: 1, MessageID: "pong" + m.MessageID, RequestID: m.RequestID, Lane: scheduler.Control, Payload: payload}); err != nil {
			return nil, err
		}
		out, ok := b.rx.Next(0)
		if !ok {
			return nil, scheduler.ErrFrame
		}
		return out, nil
	}
	return nil, nil
}
func (b *benchmark) pong(raw []byte) error {
	if err := b.tx.Receive(raw); err != nil {
		return err
	}
	if m, ok := b.tx.Pop(); ok {
		b.receipt(m.RequestID, false)
	}
	return nil
}

type link struct {
	send     func([]byte) error
	buffered func() uint64
	close    func()
}

func (b *benchmark) pump(l link) {
	retry := time.NewTicker(2 * time.Millisecond)
	defer retry.Stop()
	for b.ctx.Err() == nil {
		if raw, ok := b.tx.Next(l.buffered()); ok {
			if err := l.send(raw); err != nil {
				b.fail(err)
				return
			}
			continue
		}
		select {
		case <-b.ctx.Done():
			return
		case <-b.wake:
		case <-retry.C:
		}
	}
}

func (b *benchmark) produce() {
	data := bytes.Repeat([]byte{0x4b}, chunkBytes)
	encoded := crypto.Encode(data)
	hash := crypto.SHA256(data)
	play := time.NewTicker(4 * time.Millisecond)
	bulk := time.NewTicker(time.Millisecond)
	ping := time.NewTicker(50 * time.Millisecond)
	cancel := time.NewTicker(200 * time.Millisecond)
	defer play.Stop()
	defer bulk.Stop()
	defer ping.Stop()
	defer cancel.Stop()
	group, offset := "background", 0
	for j := 0; ; j++ {
		id := "m" + strconv.Itoa(j)
		m := scheduler.Message{Version: 1, MessageID: id, RequestID: id}
		select {
		case <-b.ctx.Done():
			return
		case <-play.C:
			m.Lane = scheduler.Playback
			m.Payload = []byte(`{"kind":"hls_segment","sessionId":"play","segmentId":"` + id + `","dataBase64Url":"` + encoded + `"}`)
		case <-bulk.C:
			m.Lane = scheduler.Transfer
			m.RequestID = group
			m.Payload = []byte(`{"kind":"upload_chunk","uploadId":"` + group + `","offset":"` + strconv.Itoa(offset) + `","sha256":"` + hash + `","dataBase64Url":"` + encoded + `"}`)
		case <-ping.C:
			m.Lane = scheduler.Control
			m.Payload = []byte(`{"kind":"ping","nonce":"` + id + `","sentAt":"` + time.Now().UTC().Format(time.RFC3339Nano) + `"}`)
		case <-cancel.C:
			m.Lane = scheduler.Control
			m.Payload = []byte(`{"kind":"cancel","targetRequestId":"` + group + `"}`)
			group = "next" + id
			offset = 0
		}
		if b.enqueue(m) && m.Lane == scheduler.Transfer {
			offset += chunkBytes
		}
	}
}
func percentile(values []time.Duration, p int) float64 {
	return float64(values[(len(values)*p-1)/100]) / float64(time.Millisecond)
}
func run(duration time.Duration, h2 bool) (result, error) {
	config := scheduler.Config{HTTP2: h2, MaxMessageSize: scheduler.MaxFrame, ControlSlots: 16, PlaybackSlots: 8, TransferSlots: 8, Low: low, High: high}
	tx, err := scheduler.New(config)
	if err != nil {
		return result{}, err
	}
	rx, err := scheduler.New(config)
	if err != nil {
		return result{}, err
	}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	b := &benchmark{ctx: ctx, tx: tx, rx: rx, wake: make(chan struct{}, 1), failure: make(chan error, 1), sent: make(map[string]time.Time)}
	name, open := "mtls_http2", b.http2
	if !h2 {
		name, open = "pion_webrtc_v4_host", b.pion
	}
	l, err := open()
	if err != nil {
		return result{}, err
	}
	defer l.close()
	start := time.Now()
	var work sync.WaitGroup
	work.Go(func() { b.pump(l) })
	work.Go(b.produce)
	select {
	case <-time.After(duration):
	case err = <-b.failure:
	}
	elapsed := time.Since(start).Seconds()
	cancel()
	work.Wait()
	if err != nil {
		return result{}, err
	}
	b.mu.Lock()
	defer b.mu.Unlock()
	slices.Sort(b.pings)
	slices.Sort(b.cancels)
	if len(b.pings) == 0 || len(b.cancels) == 0 || b.playback.Load() == 0 || b.bulk.Load() == 0 {
		return result{}, errors.New("insufficient samples")
	}
	r := result{Transport: name, Duration: elapsed, Samples: len(b.pings),
		P50: percentile(b.pings, 50), P95: percentile(b.pings, 95), Max: percentile(b.pings, 100),
		Playback: float64(b.playback.Load()) * 8 / elapsed / 1e6, Transfer: float64(b.bulk.Load()) * 8 / elapsed / 1e6,
		Cancels: len(b.cancels), CancelP95: percentile(b.cancels, 95), CancelMax: percentile(b.cancels, 100),
		LowEvents: b.lowEvents.Load(), Stats: tx.Stats()}
	r.Purged += rx.Stats().Purged
	r.MaxFrameBytes = max(r.MaxFrameBytes, rx.Stats().MaxFrameBytes)
	return r, nil
}

func main() {
	duration := flag.Duration("duration", 3*time.Second, "measurement time per transport (minimum 1s)")
	flag.Parse()
	if *duration < time.Second {
		flag.Usage()
		os.Exit(2)
	}
	// Compile and warm the shared schema before either measurement.
	if _, err := scheduler.Encode(scheduler.Message{Version: 1, MessageID: "warm", RequestID: "warm", Lane: scheduler.Control, Payload: []byte(`{"kind":"cancel","targetRequestId":"warmup"}`)}); err != nil {
		panic(err)
	}
	var reports []result
	for _, h2 := range []bool{true, false} {
		r, err := run(*duration, h2)
		if err != nil {
			fmt.Fprintln(os.Stderr, "loopback benchmark failed on", map[bool]string{true: "HTTP/2", false: "WebRTC"}[h2])
			os.Exit(1)
		}
		reports = append(reports, r)
	}
	enc := json.NewEncoder(os.Stdout)
	enc.SetIndent("", "  ")
	if err := enc.Encode(reports); err != nil {
		os.Exit(1)
	}
}
