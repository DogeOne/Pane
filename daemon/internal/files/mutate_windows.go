package files

import (
	"bytes"
	"context"
	"crypto/rand"
	"crypto/sha256"
	"errors"
	"io"
	"os"
	"runtime"
	"strings"
	"unsafe"

	"golang.org/x/sys/windows"
)

type destination struct {
	parent *node
	name   string
	perms  Permissions
	owner  *share
}

func (v *view) destination(t Target, op operation) (destination, error) {
	return v.destinationOutside(t, op, "")
}

func (v *view) destinationOutside(t Target, op operation, sourceDir string) (destination, error) {
	d, err := v.parentFor(t, op)
	if err != nil {
		return destination{}, err
	}
	if sourceDir != "" && within(d.parent.path, sourceDir) {
		return destination{}, InvalidPath
	}
	// Inspect collisions so that aliased share roots, junctions and hard links
	// are refused as such. The kernel still enforces no replacement at commit.
	exists, err := d.parent.open(d.name, 0, shareAll, windows.FILE_OPEN, 0)
	if err == nil {
		exists.Close()
		if _, err := v.permissions(d.owner, exists.path, true); err != nil {
			return destination{}, err
		}
		return destination{}, AccessDenied
	}
	if !errors.Is(err, os.ErrNotExist) {
		return destination{}, err
	}
	return d, nil
}

func (v *view) parentFor(t Target, op operation) (destination, error) {
	if t.FileID != "" {
		return destination{}, InvalidPath
	}
	s, rel, _, err := v.resolve(t, op)
	if err != nil {
		return destination{}, err
	}
	root, err := v.rootOf(s)
	if err != nil {
		return destination{}, err
	}
	i := strings.LastIndexByte(rel, '/') + 1
	parent, err := v.walkChecked(root, strings.TrimSuffix(rel[:i], "/"), list, shareRW, v.descend(s, op))
	if err != nil {
		return destination{}, wire(err)
	}
	if err := v.descend(s, op)(parent); err != nil {
		return destination{}, err
	}
	if !parent.dir() {
		return destination{}, InvalidPath
	}
	name := rel[i:]
	p, err := v.permissions(s, parent.path+`\`+name, true)
	if err != nil {
		return destination{}, err
	}
	if !op.allowed(p) {
		return destination{}, AccessDenied
	}
	return destination{parent, name, p, s}, nil
}

// The final effect is serialized with share changes. No user-supplied stream
// or lengthy copy is allowed under the lock.
func (v *view) commit(fn func() error) error {
	if err := v.stable(); err != nil {
		return err
	}
	v.registry.mu.Lock()
	defer v.registry.mu.Unlock()
	if v.policy.Err() != nil || v.request != nil && v.request.Err() != nil {
		return AccessDenied
	}
	return fn()
}

func (r *Registry) Mkdir(device string, dest Target) error {
	return r.MkdirContext(context.Background(), device, dest)
}

func (r *Registry) MkdirContext(ctx context.Context, device string, dest Target) error {
	v := r.begin(device)
	v.request = ctx
	defer v.close()
	d, err := v.destination(dest, organize)
	if err != nil {
		return err
	}
	return v.commit(func() error {
		n, err := d.parent.open(d.name, list, shareRW, windows.FILE_CREATE, windows.FILE_DIRECTORY_FILE)
		if err != nil {
			return wire(err)
		}
		return n.Close()
	})
}

// Upload publishes a new name only after verifying size and SHA-256. Collision
// resolution/overwrite approval belongs above this create-only primitive.
func (r *Registry) Upload(device string, dest Target, src io.Reader, size int64, digest [sha256.Size]byte) error {
	if size < 0 || src == nil {
		return InvalidPath
	}
	v := r.begin(device)
	defer v.close()
	d, err := v.destination(dest, upload)
	if err != nil {
		return err
	}
	return v.publish(d, src, size, &digest, nil, false)
}

func (r *Registry) Copy(device string, src, dest Target) error {
	return r.Organize(context.Background(), device, "copy", src, dest)
}
func (r *Registry) Move(device string, src, dest Target) error {
	return r.Organize(context.Background(), device, "move", src, dest)
}
func (r *Registry) Rename(device string, src, dest Target) error {
	return r.Organize(context.Background(), device, "rename", src, dest)
}

func volume(path string) string {
	v, _, _ := strings.Cut(path[len(`\\?\`):], `\`)
	return v
}

func (r *Registry) Organize(ctx context.Context, device, op string, src, dest Target) error {
	return r.OrganizeVisible(ctx, device, op, src, dest, nil)
}

// OrganizeVisible rechecks the caller's locked trash snapshot against the
// actual handles, including tags made through another covering share.
func (r *Registry) OrganizeVisible(ctx context.Context, device, op string, src, dest Target, trash *TrashPaths) error {
	if op != "copy" && op != "move" && op != "rename" {
		return InvalidPath
	}
	move, renameOnly := op != "copy", op == "rename"
	v := r.begin(device)
	v.request = ctx
	defer v.close()
	// An open DELETE handle would prevent pinning the source as a
	// destination ancestor. Check the canonical routes before that open.
	access, sharing := uint32(read), uint32(shareRead)
	if move {
		access, sharing = 0, shareAll
	}
	o, err := v.target(src, organize, access, sharing)
	if err != nil {
		return err
	}
	if o.dir() {
		if !move {
			return AccessDenied
		}
		return v.renameDirectory(o, dest, trash)
	}
	if move {
		o, err = v.reopenForDelete(o, organize, read|del, shareRead)
		if err != nil {
			return err
		}
	}
	d, err := v.destination(dest, organize)
	if err != nil {
		return err
	}
	sameVolume := volume(o.path) == volume(d.parent.path)
	if move && sameVolume {
		return v.commit(func() error { return o.rename(d.parent, d.name) })
	}
	if renameOnly {
		return AccessDenied
	}
	// A plain byte-stream copy cannot preserve named streams. Never dispose
	// a cross-volume source with other data attached.
	if o.attrs&windows.FILE_ATTRIBUTE_ENCRYPTED != 0 {
		return AccessDenied
	}
	if !o.singleStream() {
		return ADS
	}
	return v.publish(d, o.File, o.version.Size, nil, o.node, move)
}

// Both rename and move relocate the original directory by handle. Never
// stage, merge, or dispose a tree, even if the kernel refuses the rename.
func (v *view) renameDirectory(candidate object, dest Target, trash *TrashPaths) error {
	d, err := v.destinationOutside(dest, organize, candidate.path)
	if err != nil {
		return err
	}
	if volume(candidate.path) != volume(d.parent.path) {
		return AccessDenied
	}
	o, err := v.reopenForDelete(candidate, organize, list|del, shareRead)
	if err != nil {
		return err
	}
	if v.taggedTree(trash, o.path) || v.taggedTree(trash, d.parent.path+`\`+d.name) {
		return AccessDenied
	}
	unchanged, closeWatch, err := o.watchTree()
	if err != nil {
		return err
	}
	defer closeWatch()
	err = v.walkTree(o, func(n state) error {
		if n.attrs&windows.FILE_ATTRIBUTE_READONLY != 0 {
			return AccessDenied
		}
		return nil
	})
	if err != nil {
		return err
	}
	return v.commit(func() error {
		return wire(o.renameChecked(d.parent, d.name, unchanged))
	})
}

// FILE_STREAM_INFO starts with NextEntryOffset; the unnamed data stream
// must be the only stream. A truncated or unsupported query fails closed.
func (n *node) singleStream() bool {
	defer runtime.KeepAlive(n)
	var info struct {
		Next, Length    uint32
		Size, Allocated int64
		Name            [128]uint16
	}
	err := windows.GetFileInformationByHandleEx(windows.Handle(n.Fd()), windows.FileStreamInfo, (*byte)(unsafe.Pointer(&info)), uint32(unsafe.Sizeof(info)))
	if n.dir() {
		return err == windows.ERROR_HANDLE_EOF || err == nil && info.Next == 0 && info.Length == 0
	}
	return err == nil && info.Next == 0 && info.Length == 14 && windows.UTF16ToString(info.Name[:7]) == "::$DATA"
}

type checkedWriter struct {
	view      *view
	w         io.Writer
	remaining int64
}

func (w *checkedWriter) Write(p []byte) (int, error) {
	if !w.view.current() {
		return 0, AccessDenied
	}
	if int64(len(p)) > w.remaining {
		return 0, DigestMismatch
	}
	w.remaining -= int64(len(p))
	return w.w.Write(p)
}

// stage hashes the input and independently hashes the flushed file by the
// same verified read/write handle. Restrict io.Copy to bounded chunks.
func (v *view) stage(tmp *node, src io.Reader, size int64, expected *[sha256.Size]byte) error {
	incoming := sha256.New()
	output := &checkedWriter{v, io.MultiWriter(tmp.File, incoming), size}
	count, err := io.Copy(output, struct{ io.Reader }{src})
	if err != nil {
		return Reject(err).Code
	}
	if count != size || expected != nil && !bytes.Equal(incoming.Sum(nil), expected[:]) {
		return DigestMismatch
	}
	if tmp.Sync() != nil {
		return AccessDenied
	}
	s, err := inspect(tmp.File)
	if err != nil {
		return err
	}
	if !s.samePlace(tmp.state) || s.version.Size != size {
		return DigestMismatch
	}
	verified := sha256.New()
	count, err = io.Copy(&checkedWriter{v, verified, size}, io.NewSectionReader(tmp.File, 0, size))
	if err != nil {
		return Reject(err).Code
	}
	if count != size || !bytes.Equal(incoming.Sum(nil), verified.Sum(nil)) {
		return DigestMismatch
	}
	return nil
}

func (v *view) publish(d destination, src io.Reader, size int64, digest *[sha256.Size]byte, source *node, move bool) error {
	if source != nil && source.dir() {
		return AccessDenied
	}
	tmp, err := d.parent.open(stagePrefix+rand.Text(), read|windows.FILE_WRITE_DATA|del, shareRead, windows.FILE_CREATE, windows.FILE_NON_DIRECTORY_FILE)
	if err != nil {
		return wire(err)
	}
	published := false
	defer func() {
		if !published {
			tmp.dispose()
		}
		tmp.Close()
	}()
	if err := v.stage(tmp, src, size, digest); err != nil {
		return err
	}
	return v.commit(func() error {
		if source != nil {
			s, err := inspect(source.File)
			if err != nil {
				return err
			}
			if s.readOnlyFile() {
				return AccessDenied
			}
			if s.version != source.version || !s.samePlace(source.state) {
				return VersionMismatch
			}
			if move && !source.singleStream() {
				return ADS
			}
		}
		if err := tmp.rename(d.parent, d.name); err != nil {
			return err
		}
		published = true
		// Destination is complete and still excludes writers. On any failure
		// removing the original, keep the verified copy and signal failure.
		if move {
			return source.dispose()
		}
		return nil
	})
}
