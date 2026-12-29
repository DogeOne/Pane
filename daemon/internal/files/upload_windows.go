package files

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"errors"
	"fmt"
	"io"
	"os"
	"path"
	"strings"
	"sync"
	"unicode/utf16"

	"golang.org/x/sys/windows"
)

// UploadStage owns the only data handle to an unpublished file. Its private
// name is excluded from every Registry operation, including via short aliases.
// Share changes and revocation of this device invalidate the original grant.
type UploadStage struct {
	mu          sync.Mutex
	v           *view
	dest        Target
	parent      state
	tmp         *node
	replace     *state
	publishedID string
	grant       context.Context
	cancel      context.CancelFunc
	stop        func() bool
}

func (r *Registry) BeginUpload(device string, dest Target, overwrite bool) (*UploadStage, error) {
	v := r.begin(device)
	defer v.close()
	d, err := v.parentFor(dest, upload)
	if err != nil {
		return nil, err
	}
	u := &UploadStage{v: v, dest: dest, parent: d.parent.state}
	existing, err := d.parent.open(d.name, 0, shareAll, windows.FILE_OPEN, 0)
	if err == nil {
		defer existing.Close()
		p, err := v.permissions(d.owner, existing.path, true)
		if err != nil || !p.Upload || existing.dir() {
			return nil, AccessDenied
		}
		if overwrite {
			if existing.readOnlyFile() || existing.path != d.parent.path+`\`+d.name {
				return nil, AccessDenied
			}
			u.replace = &existing.state
		}
	} else if !errors.Is(err, os.ErrNotExist) || overwrite {
		return nil, wire(err)
	}
	acl, err := privateACL()
	if err != nil {
		return nil, err
	}
	err = v.commit(func() error {
		tmp, err := d.parent.openWithACL(stagePrefix+rand.Text(), read|windows.FILE_WRITE_DATA|del, 0, windows.FILE_CREATE, windows.FILE_NON_DIRECTORY_FILE, acl)
		if err != nil {
			return wire(err)
		}
		u.tmp = tmp
		u.grant, u.cancel = context.WithCancel(v.policy)
		u.stop = context.AfterFunc(v.policy, func() { u.Close() })
		return nil
	})
	if err != nil {
		return nil, err
	}
	return u, nil
}

func (u *UploadStage) Close() error {
	// A confirmation may be waiting on this grant while holding mu.
	u.cancel()
	u.mu.Lock()
	defer u.mu.Unlock()
	return u.finishLocked(false)
}

func (u *UploadStage) finishLocked(published bool) error {
	if u.tmp == nil {
		return nil
	}
	u.stop()
	u.cancel()
	var err error
	if !published {
		err = u.tmp.dispose()
	}
	err = errors.Join(err, u.tmp.Close())
	u.tmp = nil
	return err
}

// Authorized covers replays after publication too, when the staging handle
// has already been closed but a client may still be retrieving its receipt.
func (u *UploadStage) Authorized() bool { return u.v.current() }

func (u *UploadStage) check() (int64, error) {
	if u.tmp == nil || u.grant.Err() != nil || !u.v.current() {
		return 0, AccessDenied
	}
	s, err := inspect(u.tmp.File)
	if err != nil {
		return 0, err
	}
	if !s.samePlace(u.tmp.state) {
		return 0, VersionMismatch
	}
	return s.version.Size, nil
}
func (u *UploadStage) Size() (int64, error) {
	u.mu.Lock()
	defer u.mu.Unlock()
	return u.check()
}
func (u *UploadStage) Append(data []byte, off int64) error {
	u.mu.Lock()
	defer u.mu.Unlock()
	size, err := u.check()
	if err != nil {
		return err
	}
	if size != off {
		return DigestMismatch
	}
	if _, err = u.tmp.WriteAt(data, off); err != nil {
		return AccessDenied
	}
	_, err = u.check()
	return err
}
func (u *UploadStage) ReadAt(data []byte, off int64) (int, error) {
	u.mu.Lock()
	defer u.mu.Unlock()
	if _, err := u.check(); err != nil {
		return 0, err
	}
	n, err := u.tmp.ReadAt(data, off)
	if err != nil && err != io.EOF {
		return 0, AccessDenied
	}
	return n, err
}

// Publish re-walks the destination and verifies the flushed object on its
// exclusive handle. Keep-both is always create-only. Overwriting requires
// a fresh, version-bound confirmation from the trusted host.
func (u *UploadStage) Publish(ctx context.Context, size int64, expected [32]byte, confirm func(context.Context, FileVersion) bool) (string, error) {
	u.mu.Lock()
	defer u.mu.Unlock()
	// Propagate both caller cancellation and the original policy epoch.
	// The grant is canceled independently of the handle-cleanup lock.
	ctx, cancel := context.WithCancel(ctx)
	stop := context.AfterFunc(u.grant, cancel)
	defer func() {
		stop()
		cancel()
		if u.tmp != nil && u.grant.Err() != nil {
			u.finishLocked(false)
		}
	}()
	actual, err := u.check()
	if err != nil {
		return "", err
	}
	if size < 0 || actual != size {
		return "", DigestMismatch
	}
	if u.tmp.Sync() != nil {
		return "", AccessDenied
	}
	hash := sha256.New()
	buf := make([]byte, 128<<10)
	for off := int64(0); off < size; {
		if ctx.Err() != nil || !u.v.current() {
			return "", AccessDenied
		}
		block := buf[:min(int64(len(buf)), size-off)]
		if _, err := u.tmp.ReadAt(block, off); err != nil {
			return "", DigestMismatch
		}
		hash.Write(block)
		off += int64(len(block))
	}
	if [32]byte(hash.Sum(nil)) != expected {
		return "", DigestMismatch
	}
	v := u.v.registry.begin(u.v.device)
	defer v.close()
	if v.policy != u.v.policy {
		return "", AccessDenied
	}
	d, err := v.parentFor(u.dest, upload)
	if err != nil {
		return "", err
	}
	if !d.parent.samePlace(u.parent) {
		return "", VersionMismatch
	}
	if u.replace != nil {
		if confirm == nil {
			return "", AccessDenied
		}
		if err := u.overwrite(ctx, v, size, expected, confirm); err != nil {
			return "", err
		}
		u.publishedID = u.replace.version.FileID
		u.finishLocked(false)
		return d.name, nil
	}
	return u.keepBoth(ctx, v, d, size)
}

// PublishedID is the committed Windows object identity, not a time-limited
// read capability. Capture it from the exclusive handle before closing.
func (u *UploadStage) PublishedID() string {
	u.mu.Lock()
	defer u.mu.Unlock()
	return u.publishedID
}

// Budget in UTF-16 units without cutting a surrogate pair. Treat a dotfile
// or a component with no room for a stem and its extension as one stem.
func suffixedName(original string, i int) (string, error) {
	suffix := fmt.Sprintf(" (%d)", i)
	ext := path.Ext(original)
	stem := strings.TrimSuffix(original, ext)
	room := 255 - len(suffix) - len(utf16.Encode([]rune(ext)))
	if stem == "" || room < 2 {
		stem, ext, room = original, "", 255-len(suffix)
	}
	for offset, r := range stem {
		room -= utf16.RuneLen(r)
		if room < 0 {
			stem = stem[:offset]
			break
		}
	}
	name := stem + suffix + ext
	return name, validate(name, true)
}

func (u *UploadStage) keepBoth(ctx context.Context, v *view, d destination, size int64) (string, error) {
	for i := 0; i < 1024; i++ {
		if ctx.Err() != nil || u.grant.Err() != nil || !v.current() {
			return "", AccessDenied
		}
		name := d.name
		if i > 0 {
			var err error
			name, err = suffixedName(d.name, i)
			if err != nil {
				return "", err
			}
		}
		p, err := v.permissions(d.owner, d.parent.path+`\`+name, true)
		if err != nil || !p.Upload {
			return "", AccessDenied
		}
		n, err := d.parent.open(name, 0, shareAll, windows.FILE_OPEN, 0)
		if err == nil {
			n.Close()
			p, err = v.permissions(d.owner, n.path, true)
			if err != nil || !p.Upload || n.dir() {
				return "", AccessDenied
			}
			continue
		}
		if !errors.Is(err, os.ErrNotExist) {
			return "", err
		}

		// Each attempt rechecks the pinned route and policy. Another
		// writer may still win this exact name after the existence check.
		err = v.commit(func() error {
			if ctx.Err() != nil || u.grant.Err() != nil {
				return AccessDenied
			}
			s, err := inspect(u.tmp.File)
			if err != nil {
				return err
			}
			if s.dir() || s.version.Size != size || !u.tmp.singleStream() {
				return DigestMismatch
			}
			return u.tmp.renameHandle(d.parent, name)
		})
		if err == errNameCollision {
			continue
		}
		if err != nil {
			return "", err
		}
		u.publishedID = u.tmp.version.FileID
		u.finishLocked(true)
		return name, nil
	}
	return "", AccessDenied
}
