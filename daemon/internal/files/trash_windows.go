package files

import (
	"errors"
	"os"
	"path/filepath"
	"strings"

	"golang.org/x/sys/windows"
)

// TrashPaths is built once per tag change. Lookups take canonical, long
// share-relative names, including when the request used an opaque file ID.
type TrashPaths struct {
	byShare map[string]map[string]bool
	count   int
}

func (p *TrashPaths) Add(shareID, rel string, directory bool) {
	if p.byShare == nil {
		p.byShare = make(map[string]map[string]bool)
	}
	paths := p.byShare[shareID]
	if paths == nil {
		paths = make(map[string]bool)
		p.byShare[shareID] = paths
	}
	paths[strings.ToUpper(rel)] = directory
	p.count++
}

func (p *TrashPaths) Count() int { return p.count }

func (v *view) hidden(p *TrashPaths, path string) bool {
	for id, s := range v.shares {
		if within(path, s.root.path) && p.Hidden(id, s.relative(path)) {
			return true
		}
	}
	return false
}

func (v *view) taggedTree(p *TrashPaths, path string) bool {
	if p == nil || p.Count() == 0 {
		return false
	}
	for id, s := range v.shares {
		if within(path, s.root.path) {
			rel := s.relative(path)
			if p.Hidden(id, rel) || p.HasUnder(id, rel) {
				return true
			}
		}
	}
	return false
}

// HasUnder reports strict descendants, including file tags. Use the same
// Windows folding as Hidden and require a full path component.
func (p *TrashPaths) HasUnder(shareID, rel string) bool {
	if p == nil || len(p.byShare[shareID]) == 0 {
		return false
	}
	if rel == "" {
		return true
	}
	prefix := strings.ToUpper(rel) + "/"
	for path := range p.byShare[shareID] {
		if strings.HasPrefix(path, prefix) {
			return true
		}
	}
	return false
}

func (p *TrashPaths) Hidden(shareID, rel string) bool {
	if p == nil || len(p.byShare[shareID]) == 0 {
		return false
	}
	paths := p.byShare[shareID]
	rel = strings.ToUpper(rel)
	if _, ok := paths[rel]; ok {
		return true
	}
	for {
		i := strings.LastIndexByte(rel, '/')
		if i < 0 {
			return false
		}
		rel = rel[:i]
		if paths[rel] {
			return true
		}
	}
}

func (s *share) relative(path string) string {
	return filepath.ToSlash(strings.TrimPrefix(strings.TrimPrefix(path, s.root.path), `\`))
}

type TrashInfo struct {
	RelativePath string
	Name         string
	IsDirectory  bool
	Version      FileVersion
}

// CheckTrashTag performs an attributes-only open. It needs recycle permission,
// never DELETE access, an extra stat grant or a Shell operation.
func (r *Registry) CheckTrashTag(device string, t Target, expected FileVersion) (TrashInfo, error) {
	v := r.begin(device)
	defer v.close()
	o, err := v.target(t, recycle, 0, shareAll)
	if err != nil {
		return TrashInfo{}, err
	}
	if !v.current() {
		return TrashInfo{}, AccessDenied
	}
	if o.version != expected {
		return TrashInfo{}, VersionMismatch
	}
	_, name := split(o.path)
	return TrashInfo{o.owner.relative(o.path), name, o.dir(), o.version}, nil
}

func (r *Registry) CanBrowseTrash(device string, t Target) bool {
	v := r.begin(device)
	defer v.close()
	_, err := v.target(t, browse, 0, shareAll)
	return err == nil && v.current()
}

func (r *Registry) CanRestoreTrash(device string, t Target) bool {
	v := r.begin(device)
	defer v.close()
	// Tags use canonical paths. A missing leaf can still be untagged.
	_, err := v.parentFor(t, recycle)
	return err == nil && v.current()
}

// TrashSnapshot includes the NTFS change stamp without changing the phone's
// FileVersion wire format.
type TrashSnapshot struct {
	FileVersion
	ChangeTime int64 `json:"changeTime,string"`
}

// InspectTrash distinguishes a missing child from an inaccessible, changed
// or unsafe root. Only a verified walk can supply evidence for pruning.
func InspectTrash(host string, root FileVersion, rel string) (string, TrashSnapshot, error) {
	if err := validate(rel, true); err != nil {
		return "", TrashSnapshot{}, err
	}
	var pins route
	defer pins.close()
	d, err := pins.root(host)
	if err != nil || !d.version.sameObject(root) {
		return "", TrashSnapshot{}, AccessDenied
	}
	full := filepath.Join(host, rel)
	n, err := pins.walk(d, rel, 0, shareAll)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return full, TrashSnapshot{}, err
		}
		return "", TrashSnapshot{}, err
	}
	if !strings.EqualFold(n.path, d.path+`\`+filepath.FromSlash(rel)) {
		return "", TrashSnapshot{}, AccessDenied
	}
	return full, TrashSnapshot{n.version, n.changeTime}, nil
}

// WithReviewedRecycleTarget is for an explicit local Windows action. Keep
// this capability separate from WithRecycleTarget, which always refuses live
// phone requests. Reopen and bind the exact version inspected for this action.
func (r *Registry) WithReviewedRecycleTarget(t Target, root, expected FileVersion, fn func(*RecycleTarget) error) error {
	return r.WithReviewedTrash(t, root, TrashSnapshot{FileVersion: expected}, fn)
}

func (r *Registry) WithReviewedTrash(t Target, root FileVersion, expected TrashSnapshot, fn func(*RecycleTarget) error) error {
	v := r.begin("local:review")
	defer v.close()
	s := v.shares[t.ShareID]
	if s == nil || !s.root.version.sameObject(root) {
		return AccessDenied
	}
	rt, err := v.recycleCandidate(t, shareRead|windows.FILE_SHARE_DELETE)
	if err != nil {
		return err
	}
	defer rt.finish()
	if rt.item.version != expected.FileVersion || (expected.ChangeTime != 0 && rt.item.changeTime != expected.ChangeTime) ||
		!strings.EqualFold(s.relative(rt.item.path), t.RelativePath) {
		return VersionMismatch
	}
	return fn(rt)
}
