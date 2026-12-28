package files

import (
	"encoding/binary"
	"errors"
	"io"
	"math"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"unicode/utf16"

	"golang.org/x/sys/windows"
)

// A directory mutation must not smuggle an unchecked descendant or a nested
// share. All child names, metadata and sizes come from opened objects.
type treeInfo struct {
	size    int64
	longest int
	entries []state
}

func (v *view) tree(o object) (treeInfo, error) {
	var info treeInfo
	err := v.walkTree(o, func(n state) error {
		info.entries = append(info.entries, n)
		info.longest = max(info.longest, len(utf16.Encode([]rune(n.path[len(o.path):]))))
		if !n.dir() {
			if n.version.Size > math.MaxInt64-info.size {
				return RecycleUnavailable
			}
			info.size += n.version.Size
		}
		return nil
	})
	return info, err
}

// Organize needs the same handle checks as recycle, without building an
// in-memory recovery manifest for every file in a large directory.
func (v *view) walkTree(o object, check func(state) error) error {
	var visit func(*node) error
	visit = func(n *node) error {
		if !v.current() {
			return AccessDenied
		}
		if n.readOnlyFile() {
			return AccessDenied
		}
		if !n.singleStream() {
			return ADS
		}
		if err := check(n.state); err != nil {
			return err
		}
		if !n.dir() {
			return nil
		}
		for {
			names, err := n.Readdirnames(128)
			if errors.Is(err, io.EOF) {
				return nil
			}
			if err != nil {
				return AccessDenied
			}
			for _, name := range names {
				child, err := n.open(name, read, shareRead, windows.FILE_OPEN, 0)
				if err != nil {
					return wire(err)
				}
				// Bin rechecks below operate on the exact receipt instead of a share.
				if o.owner != nil {
					_, err = v.permissions(o.owner, child.path, true)
				}
				if err == nil {
					err = visit(child)
				}
				child.Close()
				if err != nil {
					return err
				}
			}
		}
	}
	return visit(o.node)
}

// Recycle changes a root's name. Compare descendants relative to that
// root so a substituted file or an added descendant cannot be restored.
func (a treeInfo) matches(b treeInfo) bool {
	if len(a.entries) == 0 || len(a.entries) != len(b.entries) || a.size != b.size {
		return false
	}
	for i, old := range b.entries {
		current := a.entries[i]
		if !current.version.sameObject(old.version) || current.dir() != old.dir() ||
			!current.dir() && current.version != old.version ||
			current.path[len(a.entries[0].path):] != old.path[len(b.entries[0].path):] {
			return false
		}
	}
	return true
}

// RecycleTarget is a sealed capability for the low-level Shell adapter.
// Only a local review or an isolated test can issue one. A remote operation
// cannot bind a live path across Shell execution.
type RecycleTarget struct {
	view      *view
	item      object
	tree      treeInfo
	original  string
	armed     bool
	confirmed bool
	safeguard *stagedTree
	parent    *node
}

func (t *RecycleTarget) Path() string   { return t.original }
func (t *RecycleTarget) Volume() string { return volume(t.item.path) }
func (t *RecycleTarget) Size() int64    { return t.tree.size }
func (t *RecycleTarget) PathLength() int {
	return len(utf16.Encode([]rune(t.original))) + t.tree.longest
}

// WithRecycleTarget validates the live request but never submits it. Shell
// requires delete sharing, which would permit a file to be renamed between
// PreDeleteItem and execution. No directory handle freezes child creation.
// A receipt or a rollback copy cannot authorize an unchecked replacement.
func (r *Registry) WithRecycleTarget(device string, target Target, _ func(*RecycleTarget) error) error {
	v := r.begin(device)
	defer v.close()
	_, err := v.recycleCandidate(target, shareRead)
	if err != nil {
		return err
	}
	return RecycleUnavailable
}

func (v *view) recycleCandidate(target Target, sharing uint32) (*RecycleTarget, error) {
	o, err := v.target(target, recycle, read|del, sharing)
	if err != nil {
		return nil, err
	}
	rel := strings.TrimPrefix(o.path, `\\?\`+volume(o.path))
	if within(rel, `\$Recycle.Bin`) {
		return nil, RecycleUnavailable
	}
	tree, err := v.tree(o)
	if err != nil {
		return nil, err
	}
	if !v.current() {
		return nil, AccessDenied
	}
	original := strings.ToUpper(o.owner.host[:2]) + rel
	return &RecycleTarget{view: v, item: o, tree: tree, original: original}, nil
}

// Protect runs after the policy gate and before submitting anything to the
// Shell. The transfer flag is conditional. Keep an independent byte-verified,
// owner-only rollback copy on this volume until actual recovery is proven.
// If the bin or the copy cannot be secured, never queue the deletion.
func (t *RecycleTarget) Protect() error {
	if t.safeguard != nil || !t.view.current() {
		return RecycleUnavailable
	}
	folder, err := binFolder(t.original[:2])
	if err != nil {
		return RecycleUnavailable
	}
	base, err := t.view.root(filepath.Dir(folder))
	if err != nil {
		return RecycleUnavailable
	}
	// Require the current user's actual bin to admit new files and folders.
	bin, err := t.view.walk(base, filepath.Base(folder), list|windows.FILE_WRITE_DATA|windows.FILE_APPEND_DATA, shareRW)
	if err != nil || !bin.dir() || volume(bin.path) != t.Volume() {
		return RecycleUnavailable
	}
	parent, _ := split(t.item.path)
	for _, d := range t.view.nodes {
		if d.path == parent {
			t.parent = d
			break
		}
	}
	if t.parent == nil || t.view.stable() != nil {
		return RecycleUnavailable
	}
	guard, err := t.view.stageBackup(t.item, t.tree, t.parent)
	if err != nil {
		return RecycleUnavailable
	}
	// Descendant source handles would prevent Shell from moving the directory.
	guard.sources.close()
	t.safeguard = guard
	return nil
}

func (t *RecycleTarget) finish() {
	if t.safeguard == nil {
		return
	}
	keep := false
	defer func() { t.safeguard.finish(keep) }()
	if !t.armed || t.confirmed {
		return
	}
	// Unknown Shell outcome. Only discard the rollback if the original is
	// still present. On a collision or revocation leave the private copy for
	// local reconciliation rather than overwrite a different file.
	_, leaf := split(t.item.path)
	present, err := t.parent.open(leaf, read, shareAll, windows.FILE_OPEN, 0)
	if err == nil {
		contents, treeErr := t.view.tree(object{node: present, owner: t.item.owner})
		present.Close()
		if treeErr == nil && present.samePlace(t.item.state) && slices.Equal(contents.entries, t.tree.entries) {
			return
		}
	}
	keep = true
	if errors.Is(err, os.ErrNotExist) && t.view.current() {
		t.safeguard.restoreBackup(t.parent, leaf)
	}
}

// Arm is called once, inside PreDeleteItem. Check the exact Shell item again
// and retain the verified identity handle and parent pins through Post.
func (t *RecycleTarget) Arm(shellPath string) error {
	if t.safeguard == nil || t.armed || t.safeguard.copies.stable() != nil || shellPath != t.original || !t.view.current() || t.view.stable() != nil {
		return RecycleUnavailable
	}
	o := t.item
	rel := filepath.ToSlash(strings.TrimPrefix(o.path, o.owner.root.path+`\`))
	v := t.view.registry.begin(t.view.device)
	defer v.close()
	again, err := v.target(Path(o.owner.ShareID, rel), recycle, read, shareAll)
	if err != nil || !again.samePlace(o.state) {
		return RecycleUnavailable
	}
	info, err := v.tree(again)
	if err != nil || !slices.Equal(info.entries, t.tree.entries) || !t.view.current() {
		return RecycleUnavailable
	}
	t.armed = true
	return nil
}

// Receipt binds a verified Shell result to a device, an extant share and a
// specific $R/$I pair. It has no client-controlled fields or arbitrary restore
// path. Recovery never scans or empties the user's Recycle Bin.
type Receipt struct {
	owner                  *share
	device, original, leaf string
	data, metadata         state
	contents               treeInfo
}

func binFolder(drive string) (string, error) {
	u, err := windows.GetCurrentProcessToken().GetTokenUser()
	if err != nil {
		return "", RecycleUnavailable
	}
	return drive + `\$Recycle.Bin\` + u.User.Sid.String(), nil
}

func (r *Receipt) pair(pins *route, restore bool) (*node, *node, error) {
	folder, err := binFolder(r.original[:2])
	if err != nil {
		return nil, nil, err
	}
	dir, err := pins.root(folder)
	if err != nil {
		return nil, nil, RecycleUnavailable
	}
	access, sharing := uint32(read), uint32(shareAll)
	if restore {
		access |= del
		sharing = shareRead
	}
	data, err := dir.open(r.leaf, access, sharing, windows.FILE_OPEN, 0)
	if err != nil {
		return nil, nil, RecycleUnavailable
	}
	pins.hold(data)
	meta, err := dir.open("$I"+r.leaf[2:], access, sharing, windows.FILE_OPEN, 0)
	if err != nil {
		return nil, nil, RecycleUnavailable
	}
	pins.hold(meta)
	if meta.dir() || meta.version.Size > 4096 || !matchesOriginal(meta.File, r.original) {
		return nil, nil, RecycleUnavailable
	}
	return data, meta, nil
}

// Accept only the known v1 (fixed path) or v2 (length-prefixed path) $I
// records, with a terminated, exact UTF-16 path. Unknown formats fail closed.
func matchesOriginal(f *os.File, path string) bool {
	data, err := io.ReadAll(io.LimitReader(f, 4096))
	if err != nil || len(data) < 28 {
		return false
	}
	want, _ := windows.UTF16FromString(path)
	switch binary.LittleEndian.Uint64(data) {
	case 1:
		data = data[24:]
	case 2:
		if int(binary.LittleEndian.Uint32(data[24:])) != len(want) {
			return false
		}
		data = data[28:]
	default:
		return false
	}
	if len(data) < len(want)*2 {
		return false
	}
	for i, c := range want {
		if binary.LittleEndian.Uint16(data[i*2:]) != c {
			return false
		}
	}
	return true
}

// Confirm is called from PostDeleteItem with the new IShellItem's filesystem
// name. A successful HRESULT alone is insufficient.
func (t *RecycleTarget) Confirm(binPath string) (*Receipt, error) {
	folder, err := binFolder(t.original[:2])
	if err != nil || !t.armed || !strings.EqualFold(filepath.Dir(binPath), folder) {
		return nil, RecycleUnavailable
	}
	leaf := filepath.Base(binPath)
	if !strings.HasPrefix(leaf, "$R") || len(leaf) <= 2 {
		return nil, RecycleUnavailable
	}
	rec := &Receipt{owner: t.item.owner, device: t.view.device, original: t.original, leaf: leaf}
	var pins route
	defer pins.close()
	data, meta, err := rec.pair(&pins, false)
	if err != nil || !data.version.sameObject(t.item.version) || data.dir() != t.item.dir() ||
		volume(data.path) != t.Volume() || !data.dir() && data.version.Size != t.Size() {
		return nil, RecycleUnavailable
	}
	current, identityErr := inspect(t.item.File)
	finished, checkErr := t.view.tree(object{node: data})
	if identityErr != nil || !current.samePlace(data.state) || checkErr != nil || !finished.matches(t.tree) {
		return nil, RecycleUnavailable
	}
	rec.contents = finished
	rec.data, rec.metadata = data.state, meta.state
	t.confirmed = true
	return rec, nil
}

// Restore checks the current policy again, restores by handle without
// overwrite, then retires only the verified metadata for the restored item.
func (r *Registry) Restore(device string, dest Target, rec *Receipt) error {
	if rec == nil || device == "" || rec.device != device {
		return AccessDenied
	}
	v := r.begin(device)
	defer v.close()
	d, err := v.destination(dest, organize)
	if err != nil {
		return err
	}
	// Permission edits keep the same pinned root, removal and re-addition do not.
	if rec.owner == nil || d.owner.anchor != rec.owner.anchor || !d.perms.Organize || !d.perms.Recycle ||
		d.parent.path+`\`+d.name != `\\?\`+volume(rec.data.path)+rec.original[2:] {
		return AccessDenied
	}
	data, meta, err := rec.pair(&v.route, true)
	if err != nil {
		return err
	}
	contents, err := v.tree(object{node: data})
	if err != nil || !contents.matches(rec.contents) || data.state != rec.data || meta.state != rec.metadata {
		return VersionMismatch
	}
	return v.commit(func() error {
		if err := data.renameHandle(d.parent, d.name); err != nil {
			return wire(err)
		}
		return meta.dispose()
	})
}
