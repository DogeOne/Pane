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
	return r.enumerate(ctx, device, t, "", nil, 0, 0)
}

// Search is a live traversal. An index can use SearchHit to recheck cached
// paths before exposing them. Neither operation grants preview or download.
func (r *Registry) Search(ctx context.Context, device string, t Target, query string) ([]Entry, error) {
	if query == "" {
		return nil, InvalidPath
	}
	return r.enumerate(ctx, device, t, strings.ToLower(query), nil, 0, 0)
}

func (r *Registry) SearchHit(device string, t Target) (Entry, error) {
	v := r.begin(device)
	defer v.close()
	o, err := v.target(t, search, 0, shareAll)
	if err != nil {
		return Entry{}, err
	}
	return v.entry(o.owner, o.node)
}

// WalkSearch visits authorized share-relative names without issuing a grant
// for each indexed object. A file target visits only the file.
func (r *Registry) WalkSearch(ctx context.Context, device string, t Target, accept func(string) error) error {
	if accept == nil {
		return InvalidPath
	}
	_, err := r.enumerate(ctx, device, t, "", accept, 0, 0)
	return err
}

// ListPage traverses live permissions on every call. A cursor skips matches
// only, and cannot confer any access. Issue no grants for skipped objects.
func (r *Registry) ListPage(ctx context.Context, device string, t Target, query string, skip, limit int) ([]Entry, error) {
	if skip < 0 || limit <= 0 {
		return nil, InvalidPath
	}
	return r.enumerate(ctx, device, t, strings.ToLower(query), nil, skip, limit)
}

func (r *Registry) enumerate(ctx context.Context, device string, t Target, query string, accept func(string) error, skip, limit int) ([]Entry, error) {
	v := r.begin(device)
	defer v.close()
	op := browse
	if query != "" || accept != nil {
		op = search
	}
	if accept != nil && t.RelativePath != "" {
		o, err := v.target(t, search, 0, shareAll)
		if err != nil {
			return nil, err
		}
		rel := strings.ReplaceAll(strings.TrimPrefix(o.path, o.owner.root.path+"\\"), "\\", "/")
		if !v.current() || rel != t.RelativePath {
			return nil, AccessDenied
		}
		if err := accept(rel); err != nil {
			return nil, err
		}
		if !o.dir() {
			return nil, nil
		}
	}
	o, err := v.target(t, op, list, shareRW)
	if err != nil {
		return nil, err
	}
	if !o.dir() {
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
				if limit > 0 && len(out) >= limit {
					return nil
				}
				if ctx.Err() != nil || !v.current() {
					return AccessDenied
				}
				child, err := d.open(name, 0, shareAll, windows.FILE_OPEN, 0)
				if err != nil {
					continue
				} // no name, metadata or token for unsafe children
				p, err := v.permissions(o.owner, child.path, false)
				_, actual := split(child.path)
				if err != nil || !op.allowed(p) || actual != name {
					child.Close()
					continue
				}
				if accept != nil {
					rel := strings.ReplaceAll(strings.TrimPrefix(child.path, o.owner.root.path+"\\"), "\\", "/")
					if err := accept(rel); err != nil {
						child.Close()
						return err
					}
				} else if query == "" || strings.Contains(strings.ToLower(actual), query) {
					if skip > 0 {
						skip--
					} else {
						entry, err := v.entry(o.owner, child)
						if err != nil {
							child.Close()
							return err
						}
						out = append(out, entry)
					}
				}
				child.Close()
				if op == search && child.dir() {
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
		if err != nil {
			return nil, err
		}
		return nil, AccessDenied
	}
	return out, nil
}

type ReadMode uint8

const (
	Preview ReadMode = iota + 1
	Download
)

// VerifiedReader exposes neither a pathname nor a raw handle. Each stream
// has its own offset. Streams and ranges for one ID share a single pin.
type VerifiedReader struct {
	*readSession
	caller context.Context
	cursor sync.Mutex
	offset int64
}

// ExternalReopen is the A4 guard for consumers that insist on opening a path.
// No path-reopening consumer currently proves identity AND continuing access.
func (r *VerifiedReader) ExternalReopen() error { return ExternalReopenUnsafe }

func (r *Registry) OpenVerifiedReader(ctx context.Context, device string, t Target, mode ReadMode, expected *FileVersion) (*VerifiedReader, error) {
	v := r.begin(device)
	defer v.close()
	op := preview
	if mode == Download {
		op = download
	} else if mode != Preview {
		return nil, AccessDenied
	}
	s, err := v.acquire(ctx, t, op, expected)
	if err != nil {
		return nil, err
	}
	s.mu.Lock()
	err = s.check(ctx)
	s.mu.Unlock()
	if err != nil {
		s.close()
		return nil, err
	}
	stop := context.AfterFunc(ctx, func() { s.close() })
	context.AfterFunc(s.ctx, func() { stop() })
	return &VerifiedReader{readSession: s, caller: ctx}, nil
}

func (r *VerifiedReader) Version() FileVersion  { return r.target.version }
func (r *VerifiedReader) Done() <-chan struct{} { return r.ctx.Done() }

// Close ends the entire associated ID grant, including other streams.
func (r *VerifiedReader) Close() error { return r.close() }

func (s *readSession) check(ctx context.Context) error {
	if s.ctx.Err() != nil || ctx.Err() != nil {
		return AccessDenied
	}
	state, err := inspect(s.target.File)
	if err != nil {
		return err
	}
	if s.ctx.Err() != nil || ctx.Err() != nil {
		return AccessDenied
	}
	if !s.expires.IsZero() && !s.registry.now().Before(s.expires) {
		return FileIDExpired
	}
	if !state.samePlace(s.target.state) || state.version != s.target.version || state.changeTime != s.target.changeTime {
		return VersionMismatch
	}
	return nil
}

func (r *VerifiedReader) Read(p []byte) (int, error) {
	r.cursor.Lock()
	defer r.cursor.Unlock()
	n, err := r.ReadAt(p, r.offset)
	r.offset += int64(n)
	return n, err
}

func (r *VerifiedReader) ReadAt(p []byte, off int64) (int, error) {
	if off < 0 || off > math.MaxInt64-int64(len(p)) {
		return 0, InvalidPath
	}
	return r.readAt(r.caller, p, off)
}

func (s *readSession) readAt(ctx context.Context, p []byte, off int64) (int, error) {
	s.mu.Lock()
	n, err := s.readLocked(ctx, p, off)
	s.mu.Unlock()
	if err != nil && !errors.Is(err, io.EOF) {
		s.close()
	}
	return n, err
}

func (s *readSession) readLocked(ctx context.Context, p []byte, off int64) (int, error) {
	if err := s.check(ctx); err != nil {
		return 0, err
	}
	n, err := s.target.ReadAt(p, off)
	if changed := s.check(ctx); changed != nil {
		clear(p[:n])
		return 0, changed
	}
	if err != nil && !errors.Is(err, io.EOF) {
		clear(p[:n])
		return 0, AccessDenied
	}
	return n, err
}

// ReadRange retains the first verified data handle between calls. A completed
// request detaches its context. Cancelling an in-flight request or calling
// Release terminates the grant. A short tail read has io.ReaderAt semantics.
func (r *Registry) ReadRange(ctx context.Context, device, fileID string, version FileVersion, offset int64, p []byte) (int, error) {
	return r.readRange(ctx, device, fileID, version, offset, p, preview)
}

// ReadDownloadRange uses the download grant, independently of preview.
func (r *Registry) ReadDownloadRange(ctx context.Context, device, fileID string, version FileVersion, offset int64, p []byte) (int, error) {
	return r.readRange(ctx, device, fileID, version, offset, p, download)
}

func (r *Registry) readRange(ctx context.Context, device, fileID string, version FileVersion, offset int64, p []byte, op operation) (int, error) {
	if len(p) == 0 || int64(len(p)) > 1<<53-1 || offset < 0 || offset > math.MaxInt64-int64(len(p)) {
		return 0, InvalidPath
	}
	v := r.begin(device)
	defer v.close()
	s, err := v.acquire(ctx, ID(fileID), op, &version)
	if err != nil {
		return 0, err
	}
	stop := context.AfterFunc(ctx, func() { s.close() })
	defer stop()
	return s.readAt(ctx, p, offset)
}
