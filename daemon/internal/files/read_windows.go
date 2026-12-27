package files

import (
	"context"
	"errors"
	"io"
	"math"
	"strings"
	"sync"

	"golang.org/x/sys/windows"
)

func (r *Registry) Browse(ctx context.Context, device string, t Target) ([]Entry, error) {
	return r.enumerate(ctx, device, t, "")
}

// Search is a live traversal. An index can use SearchHit to recheck cached
// paths before exposing them. Neither operation grants preview or download.
func (r *Registry) Search(ctx context.Context, device string, t Target, query string) ([]Entry, error) {
	if query == "" {
		return nil, InvalidPath
	}
	return r.enumerate(ctx, device, t, strings.ToLower(query))
}

func (r *Registry) SearchHit(device string, t Target) (Entry, error) {
	v := r.begin(device)
	defer v.close()
	o, err := v.target(t, false, 0, shareAll)
	if err != nil {
		return Entry{}, err
	}
	if !o.perms.Search {
		return Entry{}, AccessDenied
	}
	return v.entry(o.owner, o.node)
}

func (r *Registry) enumerate(ctx context.Context, device string, t Target, query string) ([]Entry, error) {
	v := r.begin(device)
	defer v.close()
	o, err := v.target(t, false, list, shareRW)
	if err != nil {
		return nil, err
	}
	allow := func(p Permissions) bool {
		if query != "" {
			return p.Search
		}
		return p.Browse
	}
	if !o.dir() || !allow(o.perms) {
		return nil, AccessDenied
	}
	var out []Entry
	var visit func(*node) error
	visit = func(d *node) error {
		for {
			if ctx.Err() != nil || !v.current() {
				return AccessDenied
			}
			names, err := d.Readdirnames(128)
			if errors.Is(err, io.EOF) {
				return nil
			}
			if err != nil {
				return AccessDenied
			}
			for _, name := range names {
				if ctx.Err() != nil || !v.current() {
					return AccessDenied
				}
				child, err := d.open(name, 0, shareAll, windows.FILE_OPEN, 0)
				if err != nil {
					continue
				} // no name, metadata or token for unsafe children
				p, err := v.permissions(o.owner, child.path, false)
				_, actual := split(child.path)
				if err != nil || !allow(p) || actual != name {
					child.Close()
					continue
				}
				if query == "" || strings.Contains(strings.ToLower(actual), query) {
					entry, err := v.entry(o.owner, child)
					if err != nil {
						child.Close()
						return err
					}
					out = append(out, entry)
				}
				child.Close()
				if query != "" && child.dir() {
					sub, err := d.open(name, list, shareRW, windows.FILE_OPEN, 0)
					if err != nil {
						continue
					}
					if sub.samePlace(child.state) {
						err = visit(sub)
					}
					sub.Close()
					if err != nil {
						return err
					}
				}
			}
		}
	}
	if err := visit(o.node); err != nil || !v.current() || ctx.Err() != nil {
		return nil, AccessDenied
	}
	return out, nil
}

type ReadMode uint8

const (
	Preview ReadMode = iota + 1
	Download
)

// VerifiedReader deliberately exposes no path, raw descriptor or WriterTo
// shortcut. It can be used directly as exec.Cmd.Stdin or with io.Copy.
type VerifiedReader struct {
	mu       sync.Mutex
	target   *node
	registry *Registry
	ctx      context.Context
	cancel   context.CancelCauseFunc
	stop     func() bool
	closed   bool
}

// ExternalReopen is the A4 guard for consumers that insist on opening a path.
// No path-reopening consumer currently proves identity AND continuing access.
func (r *VerifiedReader) ExternalReopen() error { return ExternalReopenUnsafe }

func (r *Registry) OpenVerifiedReader(ctx context.Context, device string, t Target, mode ReadMode, expected *FileVersion) (*VerifiedReader, error) {
	v := r.begin(device)
	defer v.close()
	o, err := v.target(t, false, read, shareAll)
	if err != nil {
		return nil, err
	}
	if o.dir() || !(mode == Preview && o.perms.Preview || mode == Download && o.perms.Download) {
		return nil, AccessDenied
	}
	if expected != nil && o.version != *expected {
		return nil, VersionMismatch
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.generation != v.generation || ctx.Err() != nil {
		return nil, AccessDenied
	}
	c, cancel := context.WithCancelCause(ctx)
	reader := &VerifiedReader{target: o.node, registry: r, ctx: c, cancel: cancel}
	// Transfer only the verified file to the reader. Root and ancestor pins
	// remain owned by the request and can now be released.
	v.detach(o.node)
	r.readers[reader] = struct{}{}
	reader.stop = context.AfterFunc(c, func() { reader.Close() })
	return reader, nil
}

func (r *VerifiedReader) Version() FileVersion  { return r.target.version }
func (r *VerifiedReader) Done() <-chan struct{} { return r.ctx.Done() }

func (r *VerifiedReader) Close() error {
	reg := r.registry
	reg.mu.Lock()
	delete(reg.readers, r)
	r.cancel(AccessDenied)
	reg.mu.Unlock()
	return r.closeHandle()
}

func (r *VerifiedReader) closeHandle() error {
	// Cancel outstanding I/O before waiting for the current read. The checks
	// on either side of the read also discard bytes if cancellation raced it.
	if conn, err := r.target.SyscallConn(); err == nil {
		_ = conn.Control(func(fd uintptr) { _ = windows.CancelIoEx(windows.Handle(fd), nil) })
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.closed {
		return nil
	}
	r.closed = true
	r.stop()
	return r.target.Close()
}

func (r *VerifiedReader) check() error {
	if r.ctx.Err() != nil {
		return AccessDenied
	}
	s, err := inspect(r.target.File)
	if err == nil && (!s.samePlace(r.target.state) || s.version != r.target.version) {
		err = VersionMismatch
	}
	if err != nil {
		r.cancel(err)
	}
	return err
}

func (r *VerifiedReader) Read(p []byte) (int, error) { return r.read(p, -1) }
func (r *VerifiedReader) ReadAt(p []byte, off int64) (int, error) {
	if off < 0 || off > math.MaxInt64-int64(len(p)) {
		return 0, InvalidPath
	}
	return r.read(p, off)
}

func (r *VerifiedReader) read(p []byte, off int64) (int, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if err := r.check(); err != nil {
		return 0, err
	}
	var n int
	var err error
	if off < 0 {
		n, err = r.target.Read(p)
	} else {
		n, err = r.target.ReadAt(p, off)
	}
	if changed := r.check(); changed != nil {
		clear(p[:n])
		return 0, changed
	}
	if err != nil && !errors.Is(err, io.EOF) {
		clear(p[:n])
		return 0, AccessDenied
	}
	return n, err
}

// ReadRange uses a caller-bounded buffer. A short tail read has io.ReaderAt
// semantics. The client must supply the matching file ID and complete version.
func (r *Registry) ReadRange(ctx context.Context, device, fileID string, version FileVersion, offset int64, p []byte) (int, error) {
	if len(p) == 0 || int64(len(p)) > 1<<53-1 || offset < 0 || offset > math.MaxInt64-int64(len(p)) {
		return 0, InvalidPath
	}
	reader, err := r.OpenVerifiedReader(ctx, device, ID(fileID), Preview, &version)
	if err != nil {
		return 0, err
	}
	defer reader.Close()
	return reader.ReadAt(p, offset)
}
