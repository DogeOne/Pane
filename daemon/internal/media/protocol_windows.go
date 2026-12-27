package media

import (
	"context"
	"encoding/json/v2"
	"errors"

	"pane/daemon/internal/crypto"
	"pane/daemon/internal/files"
	"pane/daemon/internal/scheduler"
)

type Source struct {
	FileID  string            `json:"fileId"`
	Version files.FileVersion `json:"fileVersion"`
}
type OriginalRange struct {
	Kind string `json:"kind"`
	Source
	Offset int64 `json:"offset,string"`
	Length int64 `json:"length"`
}
type TailRead struct {
	Kind string `json:"kind"`
	Source
	Length int64 `json:"length"`
}
type OriginalBytes struct {
	Kind string `json:"kind"`
	Source
	Offset int64  `json:"offset,string"`
	Data   string `json:"dataBase64Url"`
}
type Cancel struct {
	Kind   string `json:"kind"`
	Target string `json:"targetRequestId"`
}
type Abort struct {
	Kind   string     `json:"kind"`
	FileID string     `json:"fileId"`
	Code   files.Code `json:"code"`
}

func abort(id string) Abort { return Abort{"media_abort", id, files.VersionMismatch} }

type Delivery struct {
	Format      string `json:"format"`
	Sequential  bool   `json:"sequential,omitzero"`
	Scope       string `json:"scope,omitzero"`
	Prepopulate *bool  `json:"prepopulate,omitzero"`
}

func FMP4() Delivery { return Delivery{Format: "fmp4", Sequential: true} }
func HLS() Delivery  { return Delivery{Format: "hls", Scope: "session", Prepopulate: new(bool)} }

type StartPlayback struct {
	Kind string `json:"kind"`
	Source
	Target        int64    `json:"targetPtsMs"`
	Mode          string   `json:"mode"`
	Quality       string   `json:"quality"`
	AudioTrack    string   `json:"audioTrack"`
	SubtitleTrack string   `json:"subtitleTrack"`
	Delivery      Delivery `json:"delivery"`
}
type Timeline struct {
	Duration     int64 `json:"originalDurationMs"`
	Position     int64 `json:"originalPositionMs"`
	WindowStart  int64 `json:"windowStartPtsMs"`
	WindowEnd    int64 `json:"windowEndPtsMs"`
	SegmentStart int64 `json:"segmentStartPtsMs"`
}
type Position struct {
	Kind      string   `json:"kind"`
	SessionID string   `json:"sessionId"`
	Timeline  Timeline `json:"timeline"`
}
type FMP4Get struct {
	Kind      string `json:"kind"`
	SessionID string `json:"sessionId"`
	Sequence  int64  `json:"sequence"`
}
type FMP4Segment struct {
	Kind      string   `json:"kind"`
	SessionID string   `json:"sessionId"`
	Sequence  int64    `json:"sequence"`
	Type      string   `json:"segmentType"`
	Last      bool     `json:"isLast"`
	Timeline  Timeline `json:"timeline"`
	Data      string   `json:"dataBase64Url"`
}
type ReadySegment struct {
	SegmentID string `json:"segmentId"`
	Start     int64  `json:"startPtsMs"`
	Duration  int64  `json:"durationMs"`
	Ready     bool   `json:"ready"`
}
type Playlist struct {
	Kind      string         `json:"kind"`
	SessionID string         `json:"sessionId"`
	Timeline  Timeline       `json:"timeline"`
	Segments  []ReadySegment `json:"segments"`
}
type HLSGet struct {
	Kind      string `json:"kind"`
	SessionID string `json:"sessionId"`
	SegmentID string `json:"segmentId"`
}
type HLSSegment struct {
	Kind      string `json:"kind"`
	SessionID string `json:"sessionId"`
	SegmentID string `json:"segmentId"`
	Data      string `json:"dataBase64Url"`
}

// Handle consumes a single v1 envelope. The caller binds playbackID to the
// local player and returns the payload with m.RequestID and a new messageId.
// Cancel is one-way. Busy, stale and malformed requests are transport errors.
func (p *Peer) Handle(ctx context.Context, playbackID string, m scheduler.Message) (any, error) {
	result, finish, err := p.HandleForDelivery(ctx, playbackID, m)
	if finish != nil {
		finish(true)
	}
	return result, err
}

// HandleForDelivery returns an optional completion callback. Call it once,
// after the final flush or on failure. Reads always give up their pin. Only
// a failed start cancels and joins the particular session it created.
func (p *Peer) HandleForDelivery(ctx context.Context, playbackID string, m scheduler.Message) (any, func(delivered bool), error) {
	if len(m.Payload) > 8192 {
		return nil, nil, crypto.ErrWire
	}
	if _, err := scheduler.Encode(m); err != nil {
		return nil, nil, crypto.ErrWire
	}
	var header struct {
		Kind string `json:"kind"`
	}
	if json.Unmarshal(m.Payload, &header) != nil {
		return nil, nil, crypto.ErrWire
	}
	if header.Kind == "cancel" {
		c, err := crypto.DecodeWire[Cancel](m.Payload)
		if err != nil {
			return nil, nil, err
		}
		p.Cancel(c.Target)
		return nil, nil, nil
	}
	ctx, end, err := p.begin(ctx, m.RequestID)
	if err != nil {
		return nil, nil, err
	}
	defer end()
	var result any
	var finish func(bool)
	var fileID string
	switch header.Kind {
	case "original_range", "tail_read":
		var r OriginalRange
		if header.Kind == "original_range" {
			r, err = crypto.DecodeWire[OriginalRange](m.Payload)
		} else {
			var tail TailRead
			tail, err = crypto.DecodeWire[TailRead](m.Payload)
			r = OriginalRange{tail.Kind, tail.Source, 0, tail.Length}
		}
		if err != nil {
			return nil, nil, err
		}
		fileID = r.FileID
		var src *source
		src, err = p.pin(ctx, r.Source)
		if err == nil {
			finish = func(bool) { p.unpin(src, false) }
			result, err = p.read(ctx, src, r)
		}
	case "start_playback":
		req, decodeErr := crypto.DecodeWire[StartPlayback](m.Payload)
		if decodeErr != nil {
			return nil, nil, decodeErr
		}
		fileID = req.FileID
		var abortStart func()
		result, abortStart, err = p.start(ctx, playbackID, m.RequestID, req)
		if abortStart != nil {
			finish = func(delivered bool) {
				if !delivered {
					abortStart()
				}
			}
		}
	case "fmp4_get":
		req, decodeErr := crypto.DecodeWire[FMP4Get](m.Payload)
		if decodeErr != nil {
			return nil, nil, decodeErr
		}
		s := p.lookup(playbackID, req.SessionID)
		if s == nil {
			return nil, nil, ErrClosed
		}
		fileID = s.req.FileID
		result, err = s.pull(ctx, req.Sequence)
	case "hls_get":
		req, decodeErr := crypto.DecodeWire[HLSGet](m.Payload)
		if decodeErr != nil {
			return nil, nil, decodeErr
		}
		s := p.lookup(playbackID, req.SessionID)
		if s == nil {
			return nil, nil, ErrClosed
		}
		fileID = s.req.FileID
		result, err = s.get(ctx, req.SegmentID)
	default:
		return nil, nil, crypto.ErrWire
	}
	if ctx.Err() != nil {
		err = ctx.Err()
	}
	if err == nil {
		return result, finish, nil
	}
	if finish != nil {
		finish(false)
	}
	if errors.Is(err, files.VersionMismatch) {
		return abort(fileID), nil, nil
	}
	return nil, nil, err
}
