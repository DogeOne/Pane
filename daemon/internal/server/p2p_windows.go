package server

import (
	"bytes"
	"context"
	"encoding/json/v2"
	"errors"
	"net/http"
	"sync"
	"sync/atomic"
	"time"

	"pane/daemon/internal/crypto"
	"pane/daemon/internal/p2p"
	"pane/daemon/internal/scheduler"
)

// Only authenticated scheduler requests enter the same allowlisted dispatcher as
// mTLS. No paths, arbitrary HTTP headers, admin calls or pairing operations
// come from the channel.
func (s *Server) serveBridge(b *p2p.Bridge, device string) {
	defer b.Close()
	ctx := b.Context()
	select {
	case <-ctx.Done():
		return
	case <-b.Ready():
	}
	policy := s.registry.PolicyFor(device)
	detach := context.AfterFunc(policy, b.Cancel)
	defer detach()
	var pending sync.WaitGroup
	defer pending.Wait()
	defer b.Cancel()
	slots := make(chan struct{}, 16)
	for ctx.Err() == nil && policy.Err() == nil {
		m, err := b.Receive(ctx)
		if err != nil {
			return
		}
		var h struct {
			Kind   string `json:"kind"`
			Nonce  string `json:"nonce"`
			SentAt string `json:"sentAt"`
		}
		if json.Unmarshal(m.Payload, &h) != nil {
			return
		}
		if h.Kind == "ping" {
			p, _ := json.Marshal(map[string]string{"kind": "pong", "nonce": h.Nonce, "sentAt": h.SentAt, "receivedAt": time.Now().UTC().Format(time.RFC3339Nano)})
			if b.Send(scheduler.Message{Version: 1, MessageID: crypto.Nonce(), RequestID: m.RequestID, Lane: scheduler.Control, Payload: p}) != nil {
				return
			}
			continue
		}
		var op string
		for path, kind := range kinds {
			if kind == h.Kind {
				op = path
				break
			}
		}
		if op == "" {
			return
		}
		if h.Kind != "cancel" {
			select {
			case slots <- struct{}{}:
			default:
				return
			}
		}
		c := s.sessionClient(ctx, ctx, device)
		if c == nil {
			return
		}
		dispatch := func() {
			defer c.requests.Done()
			if h.Kind != "cancel" {
				defer func() { <-slots }()
			}
			c.bridgeRequest(b, op, m)
		}
		if h.Kind == "cancel" {
			dispatch()
		} else {
			pending.Go(dispatch)
		}
	}
}

type bridgeResponse struct {
	b      *p2p.Bridge
	header http.Header
	// A media or download interrupt can race this request's writer.
	// Like an HTTP/2 stream reset, it affects only this response.
	aborted atomic.Bool
}

func (w *bridgeResponse) Header() http.Header { return w.header }
func (w *bridgeResponse) WriteHeader(status int) {
	if w.aborted.Load() {
		return
	}
	if status != http.StatusNoContent && status != http.StatusOK && status != http.StatusForbidden && status != http.StatusConflict {
		w.b.Cancel()
	}
}
func (w *bridgeResponse) Flush() {}
func (w *bridgeResponse) SetWriteDeadline(t time.Time) error {
	if !t.IsZero() && t.Before(time.Now()) {
		w.aborted.Store(true)
	}
	return nil
}
func (w *bridgeResponse) Write(p []byte) (int, error) {
	if w.aborted.Load() {
		return 0, context.Canceled
	}
	msg, err := scheduler.Decode(p)
	if w.aborted.Load() {
		return 0, context.Canceled
	}
	if err == nil {
		err = w.b.Send(msg)
	}
	if err != nil {
		if !errors.Is(err, scheduler.ErrCanceled) {
			w.b.Cancel()
		}
		return 0, err
	}
	return len(p), nil
}

func (c *client) bridgeRequest(b *p2p.Bridge, op string, m scheduler.Message) {
	w := &bridgeResponse{b: b, header: make(http.Header)}
	defer func() {
		if err := recover(); err != nil {
			if err != http.ErrAbortHandler {
				panic(err)
			}
			w.aborted.Store(true)
		}
	}()
	data, err := scheduler.Encode(m)
	if err != nil {
		b.Cancel()
		return
	}
	req, err := http.NewRequestWithContext(b.Context(), http.MethodPost, "/v1/"+op, bytes.NewReader(data))
	if err != nil {
		b.Cancel()
		return
	}
	c.handle(w, req)
}
