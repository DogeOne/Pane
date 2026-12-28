package server

import (
	"context"
	"crypto/sha256"
	"encoding/json/v2"
	"net/http"
	"time"

	"pane/daemon/internal/agent"
)

const agentHeartbeat = 15 * time.Second

// Only errors before the initial event can be represented by an HTTP status.
// The surrounding authenticated handler also interrupts blocked writes on
// a policy change, including device revocation.
func streamAgent(w http.ResponseWriter, ctx context.Context, m *agent.Manager, id string) error {
	changed, detach := m.Subscribe(id)
	defer detach()
	detail, err := m.SessionContext(ctx, id)
	if err != nil {
		return err
	}
	w.Header().Set("Content-Type", "text/event-stream; charset=utf-8")
	w.Header().Set("Cache-Control", "no-cache")
	w.Header().Set("X-Accel-Buffering", "no")
	rc := http.NewResponseController(w)
	_ = rc.SetReadDeadline(time.Time{})
	heartbeat := time.NewTimer(agentHeartbeat)
	defer heartbeat.Stop()
	write := func(data []byte) bool {
		_ = rc.SetWriteDeadline(time.Now().Add(30 * time.Second))
		if ctx.Err() != nil {
			return false
		}
		if _, err := w.Write(data); err != nil || rc.Flush() != nil {
			return false
		}
		heartbeat.Reset(agentHeartbeat)
		return true
	}
	var last [32]byte
	emit := func() bool {
		raw, err := json.Marshal(detail)
		if err != nil {
			return false
		}
		sum := sha256.Sum256(raw)
		if sum == last {
			return true
		}
		last = sum
		frame := append([]byte("event: detail\ndata: "), raw...)
		return write(append(frame, '\n', '\n'))
	}
	if !emit() {
		return nil
	}

	orca := detail.Session.Source == "orca_chat" || detail.Session.Source == "orca_terminal"
	var wake <-chan time.Time
	schedule := func() {
		if orca {
			delay := 4 * time.Second
			if detail.Session.Status == "working" || detail.Session.Status == "running" {
				delay = 1200 * time.Millisecond
			}
			wake = time.After(delay)
		}
	}
	schedule()
	for {
		select {
		case <-ctx.Done():
			return nil
		case <-m.Done():
			return nil
		case <-heartbeat.C:
			if !write([]byte(": keepalive\n\n")) {
				return nil
			}
		case <-changed:
			if wake == nil {
				wake = time.After(120 * time.Millisecond)
			}
		case <-wake:
			wake = nil
			detail, err = m.SessionContext(ctx, id)
			if err != nil || !emit() {
				return nil
			}
			schedule()
		}
	}
}
