package files

import (
	"context"
	"io"
	"path/filepath"
	"strings"

	"golang.org/x/sys/windows"
)

const MaxSidecarBytes = 8 << 20

type Sidecar struct {
	FileID   string      `json:"fileId"`
	Version  FileVersion `json:"fileVersion"`
	Name     string      `json:"name"`
	Language string      `json:"language"`
	Format   string      `json:"format"`
}

func subtitleFormat(name string) string {
	ext := strings.ToLower(filepath.Ext(name))
	switch ext {
	case ".srt", ".vtt", ".ass", ".ssa":
		return ext[1:]
	}
	return ""
}

func subtitleLanguage(suffix string) string {
	for _, token := range strings.FieldsFunc(strings.ReplaceAll(suffix, "_", "-"), func(r rune) bool { return r == '.' || r == ' ' }) {
		switch token {
		case "zh-cn", "zh-sg", "zh-tw", "zh-hk":
			return "zh-" + strings.ToUpper(token[3:])
		case "zh-hans", "chs":
			return "zh-Hans"
		case "zh-hant", "cht":
			return "zh-Hant"
		}
		for part := range strings.SplitSeq(token, "-") {
			switch part {
			case "zh", "zho", "chi":
				return "zh"
			case "en", "eng":
				return "en"
			case "ja", "jpn":
				return "ja"
			case "ko", "kor":
				return "ko"
			case "fr", "fra", "fre":
				return "fr"
			case "es", "spa":
				return "es"
			case "de", "deu", "ger":
				return "de"
			}
		}
	}
	return ""
}

func matchSidecar(stem, name string) (format, language string) {
	format = subtitleFormat(name)
	if format == "" {
		return "", ""
	}
	base := strings.ToLower(name[:len(name)-len(format)-1])
	suffix, ok := strings.CutPrefix(base, stem)
	if !ok || suffix != "" && (len(suffix) < 2 || !strings.ContainsAny(suffix[:1], "._-")) {
		return "", ""
	}
	if suffix == "" {
		return format, ""
	}
	return format, subtitleLanguage(suffix[1:])
}

// Sidecars never accepts a directory or stem supplied by the peer. The
// canonical video handle pins the route while the parent is opened for list.
func (r *Registry) Sidecars(ctx context.Context, device, id string, version FileVersion, trash *TrashPaths) ([]Sidecar, error) {
	v := r.begin(device)
	defer v.close()
	v.request = ctx
	video, err := v.target(ID(id), preview, read, shareRead)
	if err != nil {
		return nil, err
	}
	if video.version != version {
		return nil, VersionMismatch
	}
	parent, name := split(video.path)
	stem := strings.ToLower(strings.TrimSuffix(name, filepath.Ext(name)))
	if video.dir() || stem == "" || subtitleFormat(name) != "" || v.hidden(trash, video.path) || !v.current() {
		return nil, AccessDenied
	}
	p, err := v.permissions(video.owner, parent, false)
	if err != nil || !p.Preview {
		return nil, AccessDenied
	}
	out := []Sidecar{}
	if !p.Browse {
		return out, nil
	}
	d, err := v.target(Path(video.owner.ShareID, video.owner.relative(parent)), browse, list, shareRW)
	if err != nil || !d.dir() || d.path != parent {
		return nil, AccessDenied
	}
	names, err := d.Readdirnames(512)
	if err != nil && err != io.EOF {
		return nil, AccessDenied
	}
	for _, name := range names {
		if !v.current() {
			return nil, AccessDenied
		}
		format, language := matchSidecar(stem, name)
		if format == "" {
			continue
		}
		child, err := d.open(name, read, shareRead, windows.FILE_OPEN, windows.FILE_NON_DIRECTORY_FILE)
		if err != nil {
			continue
		}
		_, actual := split(child.path)
		allowed, err := v.permissions(video.owner, child.path, false)
		if err != nil || !allowed.Browse || !allowed.Preview || actual != name || child.dir() ||
			child.version.Size > MaxSidecarBytes || v.hidden(trash, child.path) {
			child.Close()
			continue
		}
		entry, err := v.issue(video.owner, child.state, true)
		child.Close()
		if err != nil {
			return nil, err
		}
		out = append(out, Sidecar{entry.FileID, entry.Version, entry.Name, language, format})
		if len(out) == 16 {
			break
		}
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	tok, live := r.tokens[id]
	if !live || !r.now().Before(tok.expires) || ctx.Err() != nil || v.policy.Err() != nil {
		return nil, AccessDenied
	}
	return out, nil
}

// Check the pinned file and the current trash snapshot before reading and
// again after conversion. Never expose a host path to the encoder.
func (r *VerifiedReader) SidecarFormat(trash *TrashPaths) (string, error) {
	v := r.registry.begin(r.device)
	defer v.close()
	_, name := split(r.target.path)
	format := subtitleFormat(name)
	if format == "" || r.target.dir() || r.Version().Size > MaxSidecarBytes || v.hidden(trash, r.target.path) {
		return "", AccessDenied
	}
	if _, err := r.ReadAt(nil, 0); err != nil {
		return "", err
	}
	return format, nil
}
