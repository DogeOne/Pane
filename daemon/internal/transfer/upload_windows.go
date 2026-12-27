// Package transfer handles v1 resumable transfers and authorized search.
// Sessions are local to the authenticated device. Keep them across transport
// reconnects and Close on abandonment, expiry or daemon shutdown.
package transfer

import (
	"bytes"
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"hash"
	"io"
	"strconv"
	"sync"

	"pane/daemon/internal/crypto"
	"pane/daemon/internal/files"
	"pane/daemon/internal/idempotency"
)

const MaxChunk = 1 << 20

type SharePath struct {
	ShareID      string `json:"shareId"`
	RelativePath string `json:"relativePath"`
}
type Upload struct {
	Kind        string    `json:"kind"`
	Destination SharePath `json:"destination"`
	Size        int64     `json:"size,string"`
	SHA256      string    `json:"sha256"`
	Collision   string    `json:"collision"`
}
type UploadChunk struct {
	Kind     string `json:"kind"`
	UploadID string `json:"uploadId"`
	Offset   int64  `json:"offset,string"`
	Data     string `json:"dataBase64Url"`
	SHA256   string `json:"sha256"`
}
type Ready struct {
	Kind          string `json:"kind"`
	UploadID      string `json:"uploadId"`
	VerifiedBytes int64  `json:"verifiedBytes,string"`
}
type Commit struct {
	Kind     string              `json:"kind"`
	UploadID string              `json:"uploadId"`
	SHA256   string              `json:"sha256"`
	Binding  idempotency.Binding `json:"binding"`
}

type Session struct {
	mu         sync.Mutex
	spec       Upload
	device, id string
	stage      *files.UploadStage
	prefix     hash.Hash
	verified   int64
	published  string
}

func Start(r *files.Registry, device string, spec Upload) (*Session, Ready, error) {
	if spec.Collision == "" {
		spec.Collision = "keep_both"
	}
	if !crypto.ValidID(device) || spec.Kind != "upload" || spec.Size < 0 || !crypto.ValidDigest(spec.SHA256) ||
		(spec.Collision != "keep_both" && spec.Collision != "confirmed_overwrite") {
		return nil, Ready{}, crypto.ErrWire
	}
	d := spec.Destination
	stage, err := r.BeginUpload(device, files.Path(d.ShareID, d.RelativePath), spec.Collision == "confirmed_overwrite")
	if err != nil {
		return nil, Ready{}, err
	}
	s := &Session{spec: spec, device: device, id: rand.Text(), stage: stage, prefix: sha256.New()}
	return s, s.ready(), nil
}
func (s *Session) ready() Ready { return Ready{"upload_ready", s.id, s.verified} }
func (s *Session) Close() error { return s.stage.Close() }

func (s *Session) Write(device string, c UploadChunk) (Ready, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if device != s.device || c.UploadID != s.id {
		return Ready{}, files.AccessDenied
	}
	if c.Kind != "upload_chunk" || len(c.Data) > base64.RawURLEncoding.EncodedLen(MaxChunk) {
		return Ready{}, crypto.ErrWire
	}
	data, err := crypto.Decode(c.Data)
	if err != nil || c.Offset != s.verified || int64(len(data)) > s.spec.Size-s.verified || crypto.SHA256(data) != c.SHA256 {
		return Ready{}, files.DigestMismatch
	}
	if err = s.stage.Append(data, c.Offset); err != nil {
		return Ready{}, err
	}
	s.prefix.Write(data)
	s.verified += int64(len(data))
	return s.ready(), nil
}

// Resume authenticates the entire saved prefix against the rolling digest
// before offering a nonzero resume offset. Never infer a prefix from length.
func (s *Session) Resume(ctx context.Context, device, id string) (Ready, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if device != s.device || id != s.id {
		return Ready{}, files.AccessDenied
	}
	size, err := s.stage.Size()
	if err != nil {
		return Ready{}, err
	}
	h := sha256.New()
	buf := make([]byte, 128<<10)
	src := io.NewSectionReader(s.stage, 0, size)
	for n := int64(0); n < size; {
		if ctx.Err() != nil {
			return Ready{}, ctx.Err()
		}
		count, err := src.Read(buf)
		if err != nil {
			return Ready{}, err
		}
		h.Write(buf[:count])
		n += int64(count)
	}
	if size != s.verified || !bytes.Equal(h.Sum(nil), s.prefix.Sum(nil)) {
		s.Close()
		return Ready{}, files.DigestMismatch
	}
	return s.ready(), nil
}

// CommitBody includes every effective upload parameter, not only the handle.
func CommitBody(spec Upload, id string) idempotency.Body {
	if spec.Collision == "" {
		spec.Collision = "keep_both"
	}
	return idempotency.Body{Target: spec.Destination, Arguments: map[string]any{
		"uploadId": id, "sha256": spec.SHA256, "size": strconv.FormatInt(spec.Size, 10), "collision": spec.Collision,
	}}
}

type ConfirmOverwrite func(context.Context, SharePath, files.FileVersion) bool

// uploadScope persists only the server-verified parameters needed to
// reconstruct CommitBody after the connection's staging handles are gone.
type uploadScope struct {
	Destination files.ReceiptPath `json:"destination"`
	Size        int64             `json:"size,string"`
	SHA256      string            `json:"sha256"`
	Collision   string            `json:"collision"`
}

func ReplayCommit(ctx context.Context, l *idempotency.Ledger, r *files.Registry, device string, c Commit) (idempotency.Record, bool, error) {
	if c.Kind != "upload_commit" || c.Binding.OpType != "upload_commit" {
		return idempotency.Record{}, false, crypto.ErrWire
	}
	return l.ReplayScoped(ctx, device, c.Binding, func(raw []byte) (idempotency.Body, error) {
		scope, err := crypto.DecodeWire[uploadScope](raw)
		if err != nil {
			return idempotency.Body{}, err
		}
		if err = r.CheckReceipt(device, c.Binding.OpType, files.MutationScope{Destination: scope.Destination}); err != nil {
			return idempotency.Body{}, err
		}
		if scope.SHA256 != c.SHA256 {
			return idempotency.Body{}, files.DigestMismatch
		}
		spec := Upload{Destination: SharePath{scope.Destination.ShareID, scope.Destination.RelativePath}, Size: scope.Size, SHA256: c.SHA256, Collision: scope.Collision}
		return CommitBody(spec, c.UploadID), nil
	})
}

func (s *Session) Commit(ctx context.Context, l *idempotency.Ledger, device string, c Commit, confirm ConfirmOverwrite) (idempotency.Record, error) {
	if device != s.device || c.UploadID != s.id || !s.stage.Authorized() {
		return idempotency.Record{}, files.AccessDenied
	}
	if c.Kind != "upload_commit" || c.Binding.OpType != "upload_commit" {
		return idempotency.Record{}, crypto.ErrWire
	}
	if c.SHA256 != s.spec.SHA256 {
		return idempotency.Record{}, files.DigestMismatch
	}
	scope, err := crypto.Canonical(uploadScope{s.stage.ReceiptPath(), s.spec.Size, s.spec.SHA256, s.spec.Collision})
	if err != nil {
		return idempotency.Record{}, err
	}
	return l.ExecuteScoped(ctx, device, c.Binding, CommitBody(s.spec, s.id), scope, func(ctx context.Context) (idempotency.State, error) {
		s.mu.Lock()
		defer s.mu.Unlock()
		if s.verified != s.spec.Size {
			return idempotency.Failed, files.DigestMismatch
		}
		var verified func(context.Context, files.FileVersion) bool
		if confirm != nil {
			verified = func(grant context.Context, old files.FileVersion) bool {
				return confirm(grant, s.spec.Destination, old)
			}
		}
		digest, _ := hex.DecodeString(c.SHA256)
		name, err := s.stage.Publish(ctx, s.spec.Size, [32]byte(digest), verified)
		if err == files.ErrCommitUnknown {
			return idempotency.Uncertain, err
		}
		if err != nil {
			return idempotency.Failed, err
		}
		s.published = name
		return idempotency.Succeeded, nil
	})
}
func (s *Session) PublishedName() string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.published
}
