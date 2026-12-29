package server

import (
	"context"
	"database/sql"
	"encoding/json/jsontext"
	"encoding/json/v2"
	"errors"
	"io"
	"net/http"
	"strconv"
	"strings"
	"sync"
	"time"

	"pane/daemon/internal/crypto"
	"pane/daemon/internal/events"
	"pane/daemon/internal/files"
	"pane/daemon/internal/idempotency"
	"pane/daemon/internal/lifecycle"
	"pane/daemon/internal/media"
	"pane/daemon/internal/scheduler"
	"pane/daemon/internal/store"
	"pane/daemon/internal/transfer"
)

// Only these payload kinds can enter the wire dispatcher. HTTP paths are
// part of the direction check; schema validation alone also accepts replies.
var kinds = map[string]string{
	"files/browse": "browse", "files/search": "search", "files/stat": "stat",
	"files/organize": "organize", "files/recycle": "recoverable_delete",
	"files/upload/start": "upload", "files/upload/chunk": "upload_chunk", "files/upload/commit": "upload_commit",
	"files/download/chunk": "download", "files/download/finish": "finish_download",
	"media/original-range": "original_range", "media/tail-read": "tail_read", "media/start": "start_playback",
	"media/fmp4-get": "fmp4_get", "media/hls-get": "hls_get", "media/position": "position", "media/cancel": "cancel",
	"events/catch-up": "catch_up",
}

type subtitleRequest struct {
	media.Source
	TrackID string `json:"trackId"`
}

type subtitleResponse struct {
	subtitleRequest
	ContentType string `json:"contentType"`
	Data        string `json:"dataBase64Url"`
}

func (c *client) handle(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Pane-Media-Cache-Epoch", strconv.FormatUint(c.cacheEpoch.Load(), 10))
	op, ok := strings.CutPrefix(r.URL.Path, "/v1/")
	if !ok {
		w.WriteHeader(404)
		return
	}
	// Reject unknown paths before interpreting a method, query or body.
	if _, known := kinds[op]; !known {
		switch op {
		case "diagnostics", "shares", "remote-desktop":
			if r.Method != http.MethodGet {
				w.WriteHeader(http.StatusMethodNotAllowed)
				return
			}
		case "files/resolve", "files/upload/status", "playback/progress", "trash/tag", "trash/list", "trash/restore":
		case "remote-desktop/session", "remote-desktop/stop", "remote-desktop/stream", "remote-desktop/audio", "remote-desktop/input", "remote-desktop/clipboard":
		case "media/probe", "media/thumbnail", "media/filmstrip", "media/subtitle", "media/sidecars", "media/sidecar-vtt", "media/stop", "media/hls-playlist":
		default:
			w.WriteHeader(http.StatusNotFound)
			return
		}
	}
	controller := http.NewResponseController(w)
	_ = controller.SetReadDeadline(time.Now().Add(15 * time.Second))
	_ = controller.SetWriteDeadline(time.Now().Add(2 * time.Minute))
	// Bound large requests before reading or allocating a body. Neither
	// playback nor bulk writes can take a control or cancellation slot.
	var slots chan struct{}
	switch {
	case op == "files/upload/status": // read-only control request
	case strings.HasPrefix(op, "files/download/") || strings.HasPrefix(op, "files/upload/") || op == "files/organize":
		slots = c.server.bulk
	case op == "media/thumbnail" || op == "media/subtitle" || op == "media/sidecars" || op == "media/sidecar-vtt":
		slots = c.server.thumb
	case op == "media/filmstrip":
		slots = c.server.filmstrip
	case strings.HasPrefix(op, "media/") && op != "media/stop" && op != "media/cancel" && op != "media/position":
		slots = c.server.playback
	}
	if slots != nil {
		select {
		case slots <- struct{}{}:
			defer func() { <-slots }()
		default:
			w.WriteHeader(http.StatusTooManyRequests)
			return
		}
	}
	limit := int64(64 << 10)
	if op == "files/upload/chunk" {
		limit = 1500 << 10
	} else if op == "remote-desktop/input" || op == "remote-desktop/clipboard" {
		limit = 512 << 10 // UTF-16 input batches or 64 KiB of JSON-escaped clipboard text
	}
	raw, err := io.ReadAll(http.MaxBytesReader(w, r.Body, limit))
	if err != nil {
		w.WriteHeader(http.StatusRequestEntityTooLarge)
		return
	}
	if r.Method == "GET" && len(raw) != 0 {
		w.WriteHeader(400)
		return
	}
	if strings.HasPrefix(op, "remote-desktop/") {
		c.remoteControl(w, r, op, raw)
		return
	}
	var order files.BrowseOrder
	if op == "files/browse" && r.Method == http.MethodPost {
		order, err = browseOrder(r.URL.RawQuery)
		if err != nil {
			w.WriteHeader(400)
			return
		}
	} else if op != "playback/progress" && r.URL.RawQuery != "" {
		w.WriteHeader(400)
		return
	}
	if op == "diagnostics" {
		status, err := c.server.status(r.Context().Value(pathKey{}))
		if err != nil {
			w.WriteHeader(500)
			return
		}
		status["remoteAccess"] = c.server.remoteAccess()
		send(w, 200, status)
		return
	}
	if op == "events/catch-up" && r.Method == "POST" {
		m, err := message(op, raw)
		if err != nil {
			w.WriteHeader(400)
			return
		}
		c.catchUp(w, r, m)
		return
	}

	// Invalidate responses that were already being encoded or waiting for
	// HTTP/2 flow-control credit when permissions changed.
	epoch := c.server.registry.PolicyFor(c.device)
	ctx, cancel := context.WithCancel(r.Context())
	defer cancel()
	finished := make(chan struct{})
	interrupt := sync.OnceFunc(func() {
		cancel()
		_ = controller.SetWriteDeadline(time.Now().Add(-time.Second))
	})
	detach := context.AfterFunc(epoch, func() {
		interrupt()
		close(finished)
	})
	defer func() {
		if !detach() {
			<-finished
		}
	}()
	if op == "remote-desktop" {
		if epoch.Err() != nil || ctx.Err() != nil {
			panic(http.ErrAbortHandler)
		}
		c.remoteDesktop(w, r.WithContext(ctx))
		return
	}
	if op == "shares" {
		send(w, 200, c.server.registry.Shares())
		return
	}
	if op == "playback/progress" {
		c.progress(w, r.WithContext(ctx), raw)
		return
	}
	if op == "trash/tag" || op == "trash/list" || op == "trash/restore" {
		c.trashRequest(w, r.WithContext(ctx), op, raw)
		return
	}
	if r.Method != "POST" {
		w.WriteHeader(405)
		return
	}
	var m scheduler.Message
	if kinds[op] != "" {
		m, err = message(op, raw)
		if err != nil {
			w.WriteHeader(400)
			return
		}
	}
	if op == "media/cancel" {
		req, err := crypto.DecodeWire[media.Cancel](m.Payload)
		if err != nil {
			w.WriteHeader(400)
			return
		}
		c.cancelMedia(req.Target)
		w.WriteHeader(204)
		return
	}
	var output *delivery
	var activity lifecycle.Reason
	switch {
	case strings.HasPrefix(op, "media/") && op != "media/stop":
		id, payload := m.RequestID, []byte(m.Payload)
		if id == "" {
			id, payload = crypto.Nonce(), raw
		}
		output, err = c.track(id, payload, interrupt)
		if err != nil {
			w.WriteHeader(400)
			return
		}
		defer c.untrack(id)
		activity = lifecycle.Playback
	case slots == c.server.bulk:
		activity = lifecycle.Transfer
	}
	if activity != "" {
		lease, err := c.server.power.Acquire(activity)
		if err != nil {
			w.WriteHeader(503)
			return
		}
		defer lease.Release()
	}
	var result any
	var finish func(bool)
	switch op {
	case "files/resolve":
		result, err = c.resolveSearchHit(ctx, raw)
	case "files/upload/status":
		result, err = c.uploadStatus(ctx, raw)
	case "files/download/chunk", "files/download/finish":
		result, finish, err = c.download(ctx, op, m.Payload, interrupt)
	case "media/thumbnail":
		req, e := crypto.DecodeWire[media.ThumbnailRequest](raw)
		if e != nil {
			w.WriteHeader(400)
			return
		}
		result, err = c.media.Thumbnail(ctx, req)
	case "media/filmstrip":
		req, e := crypto.DecodeWire[media.FilmstripRequest](raw)
		if e != nil {
			w.WriteHeader(400)
			return
		}
		result, err = c.media.Filmstrip(ctx, req)
	case "media/probe":
		src, e := crypto.DecodeWire[media.Source](raw)
		if e != nil || !crypto.ValidID(src.FileID) {
			w.WriteHeader(400)
			return
		}
		var info media.Info
		info, err = c.media.Inspect(ctx, src)
		result = map[string]any{"container": info.Container, "durationMs": info.DurationMs, "bitrate": info.Bitrate, "tracks": info.ProbeTracks()}
	case "media/sidecars", "media/sidecar-vtt":
		result, err = c.sidecar(ctx, op, raw)
	case "media/subtitle":
		req, e := crypto.DecodeWire[subtitleRequest](raw)
		if e != nil || !crypto.ValidID(req.FileID) || !crypto.ValidID(req.Version.FileID) || !crypto.ValidID(req.TrackID) {
			w.WriteHeader(400)
			return
		}
		var data []byte
		data, err = c.media.Text(ctx, req.Source, req.TrackID)
		result = subtitleResponse{req, "text/vtt", crypto.Encode(data)}
	case "media/stop", "media/hls-playlist":
		req, e := crypto.DecodeWire[struct {
			Session string `json:"sessionId"`
		}](raw)
		if e != nil || !crypto.ValidID(req.Session) {
			w.WriteHeader(400)
			return
		}
		if op == "media/stop" {
			err = c.media.StopSession(player, req.Session)
		} else {
			result, err = c.media.Playlist(player, req.Session)
		}
	case "media/position":
		p, e := crypto.DecodeWire[media.Position](m.Payload)
		if e != nil {
			w.WriteHeader(400)
			return
		}
		result, err = c.media.Position(player, p.SessionID, p.Timeline.Position)
	default:
		if strings.HasPrefix(op, "media/") {
			result, finish, err = c.media.HandleForDelivery(ctx, player, m)
		} else {
			result, err = c.file(ctx, op, m.Payload, order)
		}
	}
	delivered := false
	if finish != nil {
		defer func() {
			finish(delivered && ctx.Err() == nil && epoch.Err() == nil)
		}()
	}
	// Releasing a mismatched grant also queues an abort. It must not reset
	// the denial itself while the 403 is being written.
	if output != nil && !errors.Is(err, files.VersionMismatch) {
		if a := c.beginWrite(output); a != nil {
			if op == "media/sidecars" || op == "media/sidecar-vtt" {
				send(w, http.StatusConflict, files.Reject(files.VersionMismatch))
				return
			}
			if op == "media/thumbnail" || op == "media/filmstrip" || op == "media/subtitle" {
				failure(w, "", files.VersionMismatch)
				return
			}
			reply(w, 200, m.RequestID, *a)
			return
		}
	}
	if ctx.Err() != nil || epoch.Err() != nil {
		panic(http.ErrAbortHandler)
	}
	if err != nil {
		if (op == "media/sidecars" || op == "media/sidecar-vtt") && errors.Is(err, files.VersionMismatch) {
			send(w, http.StatusConflict, files.Reject(err))
			return
		}
		if op == "files/resolve" && (errors.Is(err, files.VersionMismatch) || errors.Is(err, files.FileIDExpired)) {
			status := http.StatusConflict
			if errors.Is(err, files.FileIDExpired) {
				status = http.StatusNotFound
			}
			send(w, status, files.Reject(err))
			return
		}
		var rejection *idempotency.Rejection
		if op == "files/upload/status" && errors.As(err, &rejection) {
			send(w, http.StatusConflict, map[string]string{"code": rejection.Code})
			return
		}
		failure(w, m.RequestID, err)
		return
	}
	if op == "media/sidecar-vtt" {
		w.Header().Set("Content-Type", "text/vtt; charset=utf-8")
		w.Header().Set("Cache-Control", "no-store")
		if _, err := w.Write(result.([]byte)); err == nil {
			_ = controller.Flush()
		}
		return
	}
	if result == nil {
		w.WriteHeader(204)
		return
	}
	delivered = reply(w, 200, m.RequestID, result) == nil
}

const player = "main"

func message(op string, raw []byte) (scheduler.Message, error) {
	m, err := scheduler.Decode(raw)
	var header struct {
		Kind string `json:"kind"`
	}
	if err != nil || json.Unmarshal(m.Payload, &header) != nil || header.Kind != kinds[op] {
		return scheduler.Message{}, crypto.ErrWire
	}
	return m, nil
}

func send(w http.ResponseWriter, status int, v any) error {
	data, err := json.Marshal(v)
	if err != nil || len(data) > scheduler.MaxMessage {
		w.WriteHeader(500)
		return errors.Join(crypto.ErrWire, err)
	}
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	if n, err := w.Write(data); err != nil {
		return err
	} else if n != len(data) {
		return io.ErrShortWrite
	}
	return http.NewResponseController(w).Flush()
}

func reply(w http.ResponseWriter, status int, id string, v any) error {
	if id == "" {
		return send(w, status, v)
	}
	lane := scheduler.Control
	switch v.(type) {
	case media.OriginalBytes, media.FMP4Segment, media.HLSSegment, media.Playlist, media.Position, media.Abort:
		lane = scheduler.Playback
	case transfer.Ready, transfer.DownloadChunk, transfer.DownloadComplete:
		lane = scheduler.Transfer
	}
	payload, err := json.Marshal(v)
	if err != nil {
		w.WriteHeader(500)
		return err
	}
	m := scheduler.Message{Version: 1, MessageID: crypto.Nonce(), RequestID: id, Lane: lane, Payload: jsontext.Value(payload)}
	return send(w, status, m)
}

func failure(w http.ResponseWriter, id string, err error) {
	var rejection *idempotency.Rejection
	var code files.Code
	switch {
	case errors.As(err, &rejection):
		reply(w, 409, id, rejection)
	case errors.As(err, &code):
		reply(w, 403, id, files.Reject(code))
	case errors.Is(err, crypto.ErrWire), errors.Is(err, io.EOF):
		w.WriteHeader(400)
	case errors.Is(err, idempotency.ErrCapacity):
		w.WriteHeader(http.StatusInsufficientStorage)
	case errors.Is(err, media.ErrBusy):
		w.WriteHeader(429)
	case errors.Is(err, media.ErrLimit):
		w.WriteHeader(413)
	case errors.Is(err, media.ErrClosed), errors.Is(err, media.ErrNotReady), errors.Is(err, media.ErrSequence):
		w.WriteHeader(409)
	case errors.Is(err, media.ErrTool), errors.Is(err, media.ErrTrack), errors.Is(err, media.ErrMedia), errors.Is(err, media.ErrTarget):
		w.WriteHeader(422)
	default:
		w.WriteHeader(500)
	}
}

func (c *client) catchUp(w http.ResponseWriter, r *http.Request, m scheduler.Message) {
	req, err := crypto.DecodeWire[events.CatchUpRequest](m.Payload)
	if err != nil {
		w.WriteHeader(400)
		return
	}
	feed, err := c.server.feed(c.device)
	if err != nil {
		w.WriteHeader(500)
		return
	}
	// Historical approvals have no live target. Keep the v1 event cursor
	// and delivery semantics for the rest of the feed.
	b, err := feed.CatchUp(r.Context(), req.SinceSeq, func(context.Context, string, idempotency.ApprovalTarget) (idempotency.ApprovalTarget, bool, error) {
		return idempotency.ApprovalTarget{}, false, nil
	})
	if err != nil {
		failure(w, m.RequestID, err)
		return
	}
	w.Header().Set("Pane-Latest-Seq", strconv.FormatInt(b.LatestSeq, 10))
	w.Header().Set("Pane-History-Incomplete", strconv.FormatBool(b.HistoryIncomplete))
	if len(b.Items) == 0 {
		w.WriteHeader(204)
		return
	}
	// Exactly one notification per control envelope. Advance sinceSeq to
	// this seq, or the reported high watermark only on an empty response.
	reply(w, 200, m.RequestID, b.Items[0].Notification)
}

func (c *client) progress(w http.ResponseWriter, r *http.Request, raw []byte) {
	var p store.Progress
	var saved store.SavedProgress
	var err error
	switch r.Method {
	case "GET":
		q := r.URL.Query()
		if len(q) != 2 || len(q["shareId"]) != 1 || len(q["relativePath"]) != 1 {
			w.WriteHeader(400)
			return
		}
		p.ShareID, p.RelativePath = q.Get("shareId"), q.Get("relativePath")
	case "PUT":
		if r.URL.RawQuery != "" {
			w.WriteHeader(400)
			return
		}
		p, err = crypto.DecodeWire[store.Progress](raw)
		if err != nil {
			w.WriteHeader(400)
			return
		}
	default:
		w.WriteHeader(405)
		return
	}
	if p.RelativePath == "" {
		w.WriteHeader(400)
		return
	}
	saved, err = c.checkedProgress(r.Context(), p, r.Method == "PUT")
	switch {
	case errors.Is(err, sql.ErrNoRows):
		w.WriteHeader(404)
	case err != nil:
		failure(w, "", err)
	case r.Method == "GET":
		send(w, 200, saved)
	default:
		w.WriteHeader(204)
	}
}

// Never hold the admin policy lock while waiting on a remote HTTP/2 window.
func (c *client) checkedProgress(ctx context.Context, p store.Progress, save bool) (store.SavedProgress, error) {
	s := c.server
	s.policy.RLock()
	defer s.policy.RUnlock()
	var saved store.SavedProgress
	reader, err := s.registry.OpenVerifiedReader(ctx, c.device, files.Path(p.ShareID, p.RelativePath), files.Preview, nil)
	if err != nil {
		return saved, err
	}
	defer reader.Close()
	if !save {
		saved, err = s.db.Progress(c.device, p.ShareID, p.RelativePath)
		if err != nil {
			return saved, err
		}
		p = saved.Progress
	}
	if reader.Version() != p.Version {
		return saved, files.VersionMismatch
	}
	if save {
		err = s.db.SaveProgress(c.device, p)
	}
	return saved, err
}
