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
	if d.Kind != "download" || !crypto.ValidID(d.FileID) || d.Length < 1 || d.Length > MaxChunk ||
		d.Offset < 0 || d.Offset >= d.Version.Size {
		return DownloadChunk{}, crypto.ErrWire
	}
	data := make([]byte, min(int64(d.Length), d.Version.Size-d.Offset))
	n, err := r.ReadDownloadRange(ctx, device, d.FileID, d.Version, d.Offset, data)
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
	if d.Kind != "finish_download" || !crypto.ValidID(d.FileID) {
		return DownloadComplete{}, crypto.ErrWire
	}
	src, err := r.OpenVerifiedReader(ctx, device, files.ID(d.FileID), files.Download, &d.Version)
	if err != nil {
		if err == files.VersionMismatch {
			r.Release(device, d.FileID)
		}
		return DownloadComplete{}, err
	}
	defer src.Close()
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
