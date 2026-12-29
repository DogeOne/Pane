package media

import (
	"bytes"
	"context"
	"errors"
	"io"
	"time"
	"unicode/utf8"

	"golang.org/x/text/encoding/simplifiedchinese"
	"golang.org/x/text/encoding/unicode"
	"pane/daemon/internal/files"
)

func decodeSubtitle(raw []byte) ([]byte, error) {
	var decoded []byte
	var err error
	switch {
	case bytes.HasPrefix(raw, []byte{0xef, 0xbb, 0xbf}):
		decoded = raw[3:]
	case bytes.HasPrefix(raw, []byte{0xff, 0xfe}), bytes.HasPrefix(raw, []byte{0xfe, 0xff}):
		if len(raw)%2 != 0 {
			return nil, ErrMedia
		}
		decoded, err = unicode.UTF16(unicode.LittleEndian, unicode.ExpectBOM).NewDecoder().Bytes(raw)
	case utf8.Valid(raw):
		decoded = raw
	default:
		decoded, err = simplifiedchinese.GB18030.NewDecoder().Bytes(raw)
	}
	if err != nil || !utf8.Valid(decoded) || bytes.IndexByte(decoded, 0) >= 0 ||
		!utf8.Valid(raw) && bytes.ContainsRune(decoded, utf8.RuneError) {
		return nil, ErrMedia
	}
	return decoded, nil
}

func validWebVTT(data []byte) bool {
	line, _, _ := bytes.Cut(data, []byte{'\n'})
	line, _, _ = bytes.Cut(line, []byte{'\r'})
	rest, ok := bytes.CutPrefix(line, []byte("WEBVTT"))
	return ok && (len(rest) == 0 || rest[0] == ' ' || rest[0] == '\t') && !bytes.Contains(rest, []byte("-->")) &&
		utf8.Valid(data) && bytes.IndexByte(data, 0) < 0
}

// Always force the demuxer and restrict protocols to pipes. The peer can
// supply subtitle contents but cannot select an input URL or local path.
func (e *Engine) SidecarVTT(ctx context.Context, format string, src io.Reader) ([]byte, error) {
	ctx, cancel := context.WithTimeout(ctx, 15*time.Second)
	defer cancel()
	raw, err := io.ReadAll(io.LimitReader(src, files.MaxSidecarBytes+1))
	if err != nil {
		return nil, err
	}
	if len(raw) > files.MaxSidecarBytes {
		return nil, ErrLimit
	}
	data, err := decodeSubtitle(raw)
	if err != nil {
		return nil, err
	}
	switch format {
	case "vtt":
		if len(data) > files.MaxSidecarBytes {
			return nil, ErrLimit
		}
	case "srt", "ass", "ssa":
		if format == "ssa" {
			format = "ass" // FFmpeg's ASS demuxer also handles SSA v4.
		}
		args := []string{"-nostdin", "-hide_banner", "-v", "error", "-protocol_whitelist", "pipe", "-f", format, "-i", "pipe:0",
			"-map", "0:s:0", "-c:s", "webvtt", "-f", "webvtt", "pipe:1"}
		err = e.RunFFmpeg(ctx, args, collect(&data, files.MaxSidecarBytes), bytes.NewReader(data))
		if errors.Is(err, context.DeadlineExceeded) {
			return nil, ErrTool
		}
		if err != nil {
			return nil, err
		}
	default:
		return nil, ErrMedia
	}
	if !validWebVTT(data) {
		return nil, ErrMedia
	}
	return data, ctx.Err()
}
