package transfer

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"io"

	"pane/daemon/internal/crypto"
	"pane/daemon/internal/files"
)

type Download struct {
	Kind    string            `json:"kind"`
	FileID  string            `json:"fileId"`
	Version files.FileVersion `json:"fileVersion"`
	Offset  int64             `json:"offset,string"`
	Length  int               `json:"length"`
}
type DownloadChunk struct {
	Kind    string            `json:"kind"`
	FileID  string            `json:"fileId"`
	Version files.FileVersion `json:"fileVersion"`
	Offset  int64             `json:"offset,string"`
	Data    string            `json:"dataBase64Url"`
	SHA256  string            `json:"sha256"`
}
type FinishDownload struct {
	Kind    string            `json:"kind"`
	FileID  string            `json:"fileId"`
	Version files.FileVersion `json:"fileVersion"`
}
type DownloadComplete struct {
	Kind            string            `json:"kind"`
	FileID          string            `json:"fileId"`
	Version         files.FileVersion `json:"fileVersion"`
	WholeFileSHA256 string            `json:"wholeFileSha256"`
}

func (d Download) Read(ctx context.Context, r *files.Registry, device string) (DownloadChunk, error) {
	return d.read(r, device, func(data []byte) (int, error) {
		return r.ReadDownloadRange(ctx, device, d.FileID, d.Version, d.Offset, data)
	})
}

// ReadForDelivery returns a separately owned reference to the same pin used
// by playback. Retain it through delivery and between chunks until finish.
func (d Download) ReadForDelivery(r *files.Registry, device string) (DownloadChunk, *files.VerifiedReader, error) {
	var src *files.VerifiedReader
	chunk, err := d.read(r, device, func(data []byte) (int, error) {
		var err error
		src, err = r.OpenSharedReader(device, d.FileID, files.Download, d.Version)
		if err != nil {
			return 0, err
		}
		return src.ReadAt(data, d.Offset)
	})
	if err != nil && src != nil {
		src.Close()
		src = nil
	}
	return chunk, src, err
}

func (d Download) read(r *files.Registry, device string, read func([]byte) (int, error)) (DownloadChunk, error) {
	if d.Kind != "download" || !crypto.ValidID(d.FileID) || d.Length < 1 || d.Length > MaxChunk ||
		d.Offset < 0 || d.Offset >= d.Version.Size {
		return DownloadChunk{}, crypto.ErrWire
	}
	data := make([]byte, min(int64(d.Length), d.Version.Size-d.Offset))
	n, err := read(data)
	if err == io.EOF || err == nil && n != len(data) {
		err = files.VersionMismatch
	}
	if err != nil {
		if err == files.VersionMismatch {
			r.Release(device, d.FileID)
		}
		return DownloadChunk{}, err
	}
	return DownloadChunk{"download_chunk", d.FileID, d.Version, d.Offset, crypto.Encode(data), crypto.SHA256(data)}, nil
}

func (d FinishDownload) Finish(ctx context.Context, r *files.Registry, device string) (DownloadComplete, error) {
	done, src, err := d.FinishForDelivery(ctx, r, device)
	if src != nil {
		src.Close()
	}
	return done, err
}

// FinishForDelivery leaves the pin with the caller through the final flush.
func (d FinishDownload) FinishForDelivery(ctx context.Context, r *files.Registry, device string) (DownloadComplete, *files.VerifiedReader, error) {
	if d.Kind != "finish_download" || !crypto.ValidID(d.FileID) {
		return DownloadComplete{}, nil, crypto.ErrWire
	}
	src, err := r.OpenSharedReader(device, d.FileID, files.Download, d.Version)
	if err != nil {
		if err == files.VersionMismatch {
			r.Release(device, d.FileID)
		}
		return DownloadComplete{}, nil, err
	}
	stop := context.AfterFunc(ctx, func() { src.Close() })
	done, err := d.hash(src)
	if !stop() || ctx.Err() != nil {
		err = files.AccessDenied
	}
	if err != nil {
		src.Close()
		return DownloadComplete{}, nil, err
	}
	return done, src, nil
}

func (d FinishDownload) hash(src *files.VerifiedReader) (DownloadComplete, error) {
	sum := sha256.New()
	// Read to EOF even on an empty file. VerifiedReader checks version,
	// change time, authorization and cancellation before and after every read.
	n, err := io.Copy(sum, src)
	if err != nil {
		return DownloadComplete{}, err
	}
	if n != d.Version.Size {
		return DownloadComplete{}, files.VersionMismatch
	}
	select {
	case <-src.Done():
		return DownloadComplete{}, files.AccessDenied
	default:
	}
	return DownloadComplete{"download_complete", d.FileID, d.Version, hex.EncodeToString(sum.Sum(nil))}, nil
}
