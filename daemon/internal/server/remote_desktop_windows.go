package server

import (
	"context"
	"net/http"
	"net/url"
	"strconv"
	"time"

	"pane/daemon/internal/crypto"
	"pane/daemon/internal/remotedesktop"
	"pane/daemon/internal/transport/mtls"
)

func (c *client) remoteDesktop(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	peer, ok := mtls.Peer(ctx)
	if !ok || !peer.MutualVerification || peer.DeviceID != c.device {
		w.WriteHeader(http.StatusUnauthorized)
		return
	}
	// The business listener cancels the request on revocation or loss of
	// path admission, including while the loopback probe is in flight.
	info := c.server.remote.Describe(remotedesktop.ProbeRemote(ctx))
	if ctx.Err() != nil {
		panic(http.ErrAbortHandler)
	}
	send(w, http.StatusOK, info)
}

func remoteError(w http.ResponseWriter, err error) {
	var status int
	switch err {
	case remotedesktop.ErrDisabled, remotedesktop.ErrInput, remotedesktop.ErrClipboard, remotedesktop.ErrAudioDisabled:
		status = http.StatusForbidden
	case remotedesktop.ErrMonitorChanged, remotedesktop.ErrClipboardEmpty, remotedesktop.ErrUnavailable, remotedesktop.ErrAttached, remotedesktop.ErrAudioAttached:
		status = http.StatusConflict
	case remotedesktop.ErrSession:
		status = http.StatusNotFound
	case remotedesktop.ErrFFmpeg, remotedesktop.ErrAudioUnavailable:
		status = http.StatusServiceUnavailable
	case crypto.ErrWire:
		w.WriteHeader(http.StatusBadRequest)
		return
	default:
		w.WriteHeader(http.StatusInternalServerError)
		return
	}
	send(w, status, map[string]string{"code": err.Error()})
}

func (c *client) remoteControl(w http.ResponseWriter, r *http.Request, op string, raw []byte) {
	ctx := r.Context()
	peer, ok := mtls.Peer(ctx)
	if !ok || !peer.MutualVerification || peer.DeviceID != c.device || ctx.Err() != nil {
		w.WriteHeader(http.StatusUnauthorized)
		return
	}
	m := c.server.remote
	if r.Method == http.MethodGet && (op == "remote-desktop/stream" || op == "remote-desktop/audio" || op == "remote-desktop/clipboard") {
		q, err := url.ParseQuery(r.URL.RawQuery)
		id := q.Get("sessionId")
		if err != nil || len(q) != 1 || len(q["sessionId"]) != 1 || !crypto.ValidID(id) {
			remoteError(w, crypto.ErrWire)
			return
		}
		if op == "remote-desktop/audio" {
			stream, err := m.AttachAudio(c.device, id)
			if err != nil {
				remoteError(w, err)
				return
			}
			defer stream.Close()
			writeAudioStream(w, ctx, stream)
			return
		}
		if op == "remote-desktop/stream" {
			stream, err := m.Attach(c.device, id)
			if err != nil {
				remoteError(w, err)
				return
			}
			defer m.Stop(c.device, id)
			writeStream(w, ctx, stream)
			return
		}
		text, err := m.Clipboard(ctx, c.device, id, nil)
		if err != nil {
			remoteError(w, err)
			return
		}
		send(w, http.StatusOK, map[string]string{"text": text})
		return
	}
	if r.Method != http.MethodPost || op == "remote-desktop/stream" || op == "remote-desktop/audio" {
		w.WriteHeader(http.StatusMethodNotAllowed)
		return
	}
	if r.URL.RawQuery != "" {
		remoteError(w, crypto.ErrWire)
		return
	}
	var err error
	switch op {
	case "remote-desktop/session":
		// Preserve explicit 0/false as well as omission through DecodeWire's
		// strict JSON round trip. Null and missing required fields still fail.
		req, e := crypto.DecodeWire[struct {
			remotedesktop.Request
			HoldLeaseMs *int  `json:"holdLeaseMs,omitempty"`
			EnableAudio *bool `json:"enableAudio,omitempty"`
		}](raw)
		if e != nil {
			remoteError(w, e)
			return
		}
		_, link := mtls.Link(ctx)
		if req.HoldLeaseMs != nil {
			req.Request.HoldLeaseMs = *req.HoldLeaseMs
		}
		if req.EnableAudio != nil {
			req.Request.EnableAudio = *req.EnableAudio
		}
		info, e := m.Start(ctx, link, c.device, req.Request)
		if e != nil {
			remoteError(w, e)
			return
		}
		if ctx.Err() != nil || send(w, http.StatusOK, info) != nil {
			_ = m.Stop(c.device, info.SessionID)
		}
		return
	case "remote-desktop/input":
		req, e := crypto.DecodeWire[struct {
			SessionID string                `json:"sessionId"`
			Events    []remotedesktop.Event `json:"events"`
			Keepalive *bool                 `json:"keepalive,omitempty"`
		}](raw)
		if e != nil || !crypto.ValidID(req.SessionID) {
			remoteError(w, crypto.ErrWire)
			return
		}
		err = m.Input(ctx, c.device, req.SessionID, req.Events, req.Keepalive != nil && *req.Keepalive)
	case "remote-desktop/clipboard":
		req, e := crypto.DecodeWire[struct {
			SessionID string `json:"sessionId"`
			Text      string `json:"text"`
		}](raw)
		if e != nil || !crypto.ValidID(req.SessionID) {
			remoteError(w, crypto.ErrWire)
			return
		}
		_, err = m.Clipboard(ctx, c.device, req.SessionID, &req.Text)
	case "remote-desktop/stop":
		req, e := crypto.DecodeWire[struct {
			SessionID string `json:"sessionId"`
		}](raw)
		if e != nil || !crypto.ValidID(req.SessionID) {
			remoteError(w, crypto.ErrWire)
			return
		}
		err = m.Stop(c.device, req.SessionID)
	default:
		w.WriteHeader(http.StatusNotFound)
		return
	}
	if err != nil {
		remoteError(w, err)
		return
	}
	w.WriteHeader(http.StatusNoContent)
}

func writeStream(w http.ResponseWriter, ctx context.Context, stream remotedesktop.Stream) {
	h := w.Header()
	h.Set("Content-Type", "application/octet-stream")
	h.Set("Cache-Control", "no-store")
	h.Set("X-Pane-Stream-Width", strconv.Itoa(stream.Info.StreamWidth))
	h.Set("X-Pane-Stream-Height", strconv.Itoa(stream.Info.StreamHeight))
	h.Set("X-Pane-Encoder", stream.Info.Encoder)
	controller := http.NewResponseController(w)
	defer interruptStream(stream.Context, controller)()
	start := time.Now()
	heartbeat := time.NewTimer(2 * time.Second)
	defer heartbeat.Stop()
	var last uint64
	for {
		var frame remotedesktop.Frame
		select {
		case <-ctx.Done():
			return
		case <-stream.Context.Done():
			return
		case <-stream.Ready:
			var ok bool
			if frame, ok = stream.Next(); !ok {
				continue
			}
		case <-heartbeat.C:
		}
		_ = controller.SetWriteDeadline(time.Now().Add(8 * time.Second))
		if stream.Context.Err() != nil || ctx.Err() != nil {
			return
		}
		frame.PTSUs = max(last+1, uint64(time.Since(start).Microseconds()))
		last = frame.PTSUs
		if remotedesktop.WritePacket(w, frame) != nil || controller.Flush() != nil {
			return
		}
		heartbeat.Reset(2 * time.Second)
	}
}

// Interrupt a write already blocked on the peer's HTTP/2 receive window.
func interruptStream(ctx context.Context, controller *http.ResponseController) func() {
	done := make(chan struct{})
	stop := context.AfterFunc(ctx, func() {
		_ = controller.SetWriteDeadline(time.Now().Add(-time.Second))
		close(done)
	})
	return func() {
		if !stop() {
			<-done
		}
	}
}

func writeAudioStream(w http.ResponseWriter, ctx context.Context, stream remotedesktop.AudioStream) {
	// Defer committing 200 until COM initialization and job launch succeed.
	var f remotedesktop.AudioFrame
	select {
	case <-ctx.Done():
		return
	case <-stream.Context.Done():
		remoteError(w, remotedesktop.ErrAudioUnavailable)
		return
	case f = <-stream.Config:
	}
	h := w.Header()
	h.Set("Content-Type", "application/octet-stream")
	h.Set("Cache-Control", "no-store")
	h.Set("X-Pane-Audio-Codec", "aac")
	h.Set("X-Pane-Audio-Sample-Rate", "48000")
	h.Set("X-Pane-Audio-Channels", "2")
	controller := http.NewResponseController(w)
	defer interruptStream(stream.Context, controller)()
	heartbeat := time.NewTimer(2 * time.Second)
	defer heartbeat.Stop()
	for {
		_ = controller.SetWriteDeadline(time.Now().Add(8 * time.Second))
		if stream.Context.Err() != nil || ctx.Err() != nil ||
			remotedesktop.WriteAudioPacket(w, f) != nil || controller.Flush() != nil {
			return
		}
		heartbeat.Reset(2 * time.Second)
		select {
		case <-ctx.Done():
			return
		case <-stream.Context.Done():
			return
		case f = <-stream.Frames:
		case <-heartbeat.C:
			f = remotedesktop.AudioFrame{Flags: remotedesktop.AudioFlagHeartbeat}
		}
	}
}
