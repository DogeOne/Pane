// Package files implements the local Windows share boundary. The caller supplies
// an authenticated device ID, never a device ID or host path chosen by the peer.
package files

import (
	"errors"
	"path/filepath"
	"regexp"
	"strings"
	"time"
	"unicode"
	"unicode/utf8"
)

// Code is safe to send on the wire. Never return a PathError to the client.
type Code string

func (c Code) Error() string { return string(c) }

const (
	AccessDenied         Code = "access_denied"
	InvalidPath          Code = "invalid_path"
	ReparsePoint         Code = "reparse_point"
	ADS                  Code = "ads"
	ReservedDOSDevice    Code = "reserved_dos_device"
	MultiHardlink        Code = "multi_hardlink"
	ExternalReopenUnsafe Code = "external_reopen_unsafe"
	RecycleUnavailable   Code = "recycle_unavailable"
	VersionMismatch      Code = "version_mismatch"
	FileIDExpired        Code = "file_id_expired"
	DigestMismatch       Code = "digest_mismatch"
)

type Rejection struct {
	Kind string `json:"kind"`
	Code Code   `json:"code"`
}

func Reject(err error) Rejection {
	var code Code
	errors.As(err, &code)
	switch code {
	case AccessDenied, InvalidPath, ReparsePoint, ADS, ReservedDOSDevice, MultiHardlink, ExternalReopenUnsafe, RecycleUnavailable, VersionMismatch, FileIDExpired, DigestMismatch:
	default:
		code = AccessDenied
	}
	return Rejection{"file_error", code}
}

type Permissions struct {
	Browse   bool `json:"browse"`
	Search   bool `json:"search"`
	Stat     bool `json:"stat"`
	Preview  bool `json:"preview"`
	Upload   bool `json:"upload"`
	Download bool `json:"download"`
	Organize bool `json:"organize"`
	Recycle  bool `json:"recycle"`
}

func (p Permissions) intersect(q Permissions) Permissions {
	return Permissions{
		Browse: p.Browse && q.Browse, Search: p.Search && q.Search,
		Stat: p.Stat && q.Stat, Preview: p.Preview && q.Preview,
		Upload: p.Upload && q.Upload, Download: p.Download && q.Download,
		Organize: p.Organize && q.Organize, Recycle: p.Recycle && q.Recycle,
	}
}

type Share struct {
	Kind          string `json:"kind"`
	ShareID       string `json:"shareId"`
	OverlapPolicy string `json:"overlapPolicy"`
	Permissions
}

// Target is the internal representation after wire validation. Construct one
// with Path or ID. FileVersion.FileID is an identity, never a capability.
type Target struct {
	ShareID, RelativePath, FileID string
	snapshot                      bool
}

func Path(shareID, relativePath string) Target {
	return Target{ShareID: shareID, RelativePath: relativePath}
}
func ID(fileID string) Target { return Target{FileID: fileID} }

// SnapshotID asks OpenVerifiedReader for a request-local pin. A thumbnail
// must neither consume a listing ID nor cancel a player using that same ID.
func SnapshotID(fileID string) Target { return Target{FileID: fileID, snapshot: true} }

type FileVersion struct {
	VolumeSerial  uint64 `json:"volumeSerial,string"`
	FileID        string `json:"fileId"`
	Size          int64  `json:"size,string"`
	MtimeUnixNano int64  `json:"mtimeUnixNano,string"`
}

func (v FileVersion) sameObject(w FileVersion) bool {
	return v.VolumeSerial == w.VolumeSerial && v.FileID == w.FileID
}

type Entry struct {
	Kind        string      `json:"kind"`
	FileID      string      `json:"fileId"`
	ExpiresAt   time.Time   `json:"expiresAt"`
	Name        string      `json:"name"`
	Version     FileVersion `json:"fileVersion"`
	IsDirectory bool        `json:"isDirectory"`
}

var opaque = regexp.MustCompile(`^[A-Za-z0-9_-]{1,128}$`)

func validate(path string, mutation bool) error {
	if path == "" {
		if mutation {
			return InvalidPath
		}
		return nil
	}
	if !utf8.ValidString(path) || len(path) > 32767 || strings.ContainsAny(path, `\*?"<>|`) ||
		strings.IndexFunc(path, unicode.IsControl) >= 0 || filepath.IsAbs(path) {
		return InvalidPath
	}
	for seg := range strings.SplitSeq(path, "/") {
		if seg == "" || strings.HasSuffix(seg, ".") || strings.HasSuffix(seg, " ") {
			return InvalidPath
		}
		if strings.Contains(seg, ":") {
			return ADS
		}
		stem, _, _ := strings.Cut(seg, ".")
		stem = strings.ToUpper(strings.TrimRight(stem, " "))
		switch stem {
		case "CON", "PRN", "AUX", "NUL", "CONIN$", "CONOUT$":
			return ReservedDOSDevice
		}
		if (strings.HasPrefix(stem, "COM") || strings.HasPrefix(stem, "LPT")) &&
			utf8.RuneCountInString(stem) == 4 && strings.Contains("123456789¹²³", stem[3:]) {
			return ReservedDOSDevice
		}
	}
	return nil
}
