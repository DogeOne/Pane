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

	"golang.org/x/sys/windows"
)

// UploadStage owns the only data handle to an unpublished file. Its private
// name is excluded from every Registry operation, including via short aliases.
// Any policy change invalidates the original grant even on remove/re-add.
type UploadStage struct {
	mu      sync.Mutex
	v       *view
	dest    Target
	parent  state
	tmp     *node
	replace *state
	stop    func() bool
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
		u.stop = context.AfterFunc(r.epoch, func() { u.Close() })
		return nil
	})
	if err != nil {
		return nil, err
	}
	return u, nil
}

func (u *UploadStage) Close() error {
	u.mu.Lock()
	defer u.mu.Unlock()
	if u.tmp == nil {
		return nil
	}
	u.stop()
	err := u.tmp.dispose()
	closeErr := u.tmp.Close()
	u.tmp = nil
	return errors.Join(err, closeErr)
}

// Authorized covers replays after publication too, when the staging handle
// has already been closed but a client may still be retrieving its receipt.
func (u *UploadStage) Authorized() bool { return u.v.current() }

func (u *UploadStage) check() (int64, error) {
	if u.tmp == nil || !u.v.current() {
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
func (u *UploadStage) Publish(ctx context.Context, size int64, expected [32]byte, confirm func(FileVersion) bool) (string, error) {
	u.mu.Lock()
	defer u.mu.Unlock()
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
	if v.generation != u.v.generation {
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
		u.stop()
		u.tmp.dispose()
		u.tmp.Close()
		u.tmp = nil
		return d.name, nil
	} else {
		ext := path.Ext(d.name)
		base := strings.TrimSuffix(d.name, ext)
		for i := 1; ; i++ {
			if i > 1024 || ctx.Err() != nil || !v.current() {
				return "", AccessDenied
			}
			p, err := v.permissions(d.owner, d.parent.path+`\`+d.name, true)
			if err != nil || !p.Upload {
				return "", AccessDenied
			}
			n, err := d.parent.open(d.name, 0, shareAll, windows.FILE_OPEN, 0)
			if errors.Is(err, os.ErrNotExist) {
				break
			}
			if err != nil {
				return "", err
			}
			n.Close()
			p, err = v.permissions(d.owner, n.path, true)
			if err != nil || !p.Upload || n.dir() {
				return "", AccessDenied
			}
			d.name = fmt.Sprintf("%s (%d)%s", base, i, ext)
		}
	}
	err = v.commit(func() error {
		if ctx.Err() != nil {
			return AccessDenied
		}
		s, err := inspect(u.tmp.File)
		if err != nil {
			return err
		}
		if s.version.Size != size || !u.tmp.singleStream() {
			return DigestMismatch
		}
		return u.tmp.rename(d.parent, d.name)
	})
	if err != nil {
		return "", err
	}
	u.stop()
	u.tmp.Close()
	u.tmp = nil
	return d.name, nil
}
