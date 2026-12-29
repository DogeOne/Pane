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
	entries, _, err := r.enumerate(ctx, device, t, "", nil, 0, 0, BrowseOrder{}, nil)
	return entries, err
}

// Search is a live traversal. An index can use SearchHit to recheck cached
// paths before exposing them. Neither operation grants preview or download.
func (r *Registry) Search(ctx context.Context, device string, t Target, query string) ([]Entry, error) {
	if query == "" {
		return nil, InvalidPath
	}
	entries, _, err := r.enumerate(ctx, device, t, strings.ToLower(query), nil, 0, 0, BrowseOrder{}, nil)
	return entries, err
}

func (r *Registry) SearchHit(device string, t Target) (Entry, error) {
	v := r.begin(device)
	defer v.close()
	o, err := v.target(t, search, 0, shareAll)
	if err != nil {
		return Entry{}, err
	}
	return v.entry(o.owner, o.state)
}

type ResolveRequest struct {
	ShareID  string      `json:"shareId"`
	RootPath string      `json:"rootPath"`
	FileID   string      `json:"fileId"`
	Version  FileVersion `json:"fileVersion"`
}

// ResolveSearchHit walks only the granted name, pinning each parent against
// rename and requiring both search and browse on the way down. Never return a
// path derived from a caller-supplied basename or an unverified stale token.
func (r *Registry) ResolveSearchHit(ctx context.Context, device string, q ResolveRequest, trash *TrashPaths) (string, error) {
	if validate(q.RootPath, false) != nil || !opaque.MatchString(q.ShareID) || !opaque.MatchString(q.FileID) {
		return "", InvalidPath
	}
	v := r.begin(device)
	defer v.close()
	v.request = ctx
	s, rel, tok, err := v.resolve(ID(q.FileID), resolveHit)
	if err != nil {
		return "", err
	}
	if s.ShareID != q.ShareID || rel == "" || (q.RootPath != "" && !strings.HasPrefix(rel, q.RootPath+"/")) {
		return "", AccessDenied
	}
	o, err := v.openTarget(s, rel, tok, resolveHit, windows.FILE_READ_ATTRIBUTES, shareRead)
	if err != nil {
		return "", err
	}
	if o.version != q.Version || tok.version != q.Version || s.relative(o.path) != rel {
		return "", VersionMismatch
	}
	// An overlapping share must not expose a tagged directory through an alias.
	for id, other := range v.shares {
		if within(o.path, other.root.path) && trash.Hidden(id, other.relative(o.path)) {
			return "", AccessDenied
		}
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	if ctx.Err() != nil || v.policy.Err() != nil {
		return "", AccessDenied
	}
	if _, live := r.tokens[q.FileID]; !live || !r.now().Before(tok.expires) {
		return "", FileIDExpired
	}
	return rel, nil
}

// WalkSearch visits authorized share-relative names without issuing a grant
// for each indexed object. A file target visits only the file.
func (r *Registry) WalkSearch(ctx context.Context, device string, t Target, accept func(string) error) error {
	if accept == nil {
		return InvalidPath
	}
	_, _, err := r.enumerate(ctx, device, t, "", accept, 0, 0, BrowseOrder{}, nil)
	return err
}

// ListPage traverses live permissions on every call. A cursor skips matches
// only, and cannot confer any access. Issue no grants for skipped objects.
func (r *Registry) ListPage(ctx context.Context, device string, t Target, query string, skip, limit int) ([]Entry, error) {
	entries, _, err := r.ListPageOrdered(ctx, device, t, query, skip, limit, BrowseOrder{})
	return entries, err
}

// ListPageOrdered reports whether another page exists without granting an
// extra ID. Only single-directory browsing orders the full set of children.
func (r *Registry) ListPageOrdered(ctx context.Context, device string, t Target, query string, skip, limit int, order BrowseOrder) ([]Entry, bool, error) {
	return r.ListVisiblePage(ctx, device, t, query, skip, limit, order, nil)
}

func (r *Registry) ListVisiblePage(ctx context.Context, device string, t Target, query string, skip, limit int, order BrowseOrder, trash *TrashPaths) ([]Entry, bool, error) {
	if skip < 0 || limit <= 0 {
		return nil, false, InvalidPath
	}
	return r.enumerate(ctx, device, t, strings.ToLower(query), nil, skip, limit, order, trash)
}

func (r *Registry) enumerate(ctx context.Context, device string, t Target, query string, accept func(string) error, skip, limit int, order BrowseOrder, trash *TrashPaths) ([]Entry, bool, error) {
	v := r.begin(device)
	defer v.close()
	op := browse
	if query != "" || accept != nil {
		op = search
	}
	if accept != nil && t.RelativePath != "" {
		o, err := v.target(t, search, 0, shareAll)
		if err != nil {
			return nil, false, err
		}
		rel := strings.ReplaceAll(strings.TrimPrefix(o.path, o.owner.root.path+"\\"), "\\", "/")
		if !v.current() || rel != t.RelativePath {
			return nil, false, AccessDenied
		}
		if err := accept(rel); err != nil {
			return nil, false, err
		}
		if !o.dir() {
			return nil, false, nil
		}
	}
	o, err := v.target(t, op, list, shareRW)
	if err != nil {
		return nil, false, err
	}
	if !o.dir() {
		return nil, false, AccessDenied
	}
	var hidden map[string]bool
	if trash != nil {
		hidden = trash.byShare[o.owner.ShareID]
		if hidden != nil && trash.Hidden(o.owner.ShareID, o.owner.relative(o.path)) {
			return nil, false, nil
		}
	}
	var children []browseChild
	var out []Entry
	var more bool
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
				if more {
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
				// Skip before sorting, cursor accounting, ID issuance and recursion.
				if hidden != nil {
					if _, tagged := hidden[strings.ToUpper(o.owner.relative(child.path))]; tagged {
						child.Close()
						continue
					}
				}
				if op == browse {
					children = append(children, order.child(child.state, actual))
				} else if accept != nil {
					rel := strings.ReplaceAll(strings.TrimPrefix(child.path, o.owner.root.path+"\\"), "\\", "/")
					if err := accept(rel); err != nil {
						child.Close()
						return err
					}
				} else if strings.Contains(strings.ToLower(actual), query) {
					if skip > 0 {
						skip--
					} else if limit > 0 && len(out) == limit {
						child.Close()
						more = true
						return nil
					} else {
						entry, err := v.entry(o.owner, child.state)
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
	if err := visit(o.node); err != nil {
		return nil, false, err
	}
	if op == browse {
		children, more = order.page(children, skip, limit)
		for _, child := range children {
			if ctx.Err() != nil {
				return nil, false, AccessDenied
			}
			entry, err := v.entry(o.owner, child.state)
			if err != nil {
				return nil, false, err
			}
			out = append(out, entry)
		}
	}
	if !v.current() || ctx.Err() != nil {
		return nil, false, AccessDenied
	}
	return out, more, nil
}

type ReadMode uint8

const (
	Preview ReadMode = iota + 1
	Download
)

// VerifiedReader exposes neither a pathname nor a raw handle. Each stream
// has its own offset. Continuous streams and ranges for one ID share a pin.
type VerifiedReader struct {
	*readSession
	caller  context.Context
	cursor  sync.Mutex
	offset  int64
	done    <-chan struct{}
	release func() error
}

// ExternalReopen is the A4 guard for consumers that insist on opening a path.
// No path-reopening consumer currently proves identity AND continuing access.
func (r *VerifiedReader) ExternalReopen() error { return ExternalReopenUnsafe }

func (r *Registry) OpenVerifiedReader(ctx context.Context, device string, t Target, mode ReadMode, expected *FileVersion) (*VerifiedReader, error) {
	s, err := r.openReader(ctx, device, t, mode, expected)
	if err != nil {
		return nil, err
	}
	stop := context.AfterFunc(ctx, func() { s.close() })
	context.AfterFunc(s.ctx, func() { stop() })
	return &VerifiedReader{readSession: s, caller: ctx, done: s.ctx.Done(), release: s.close}, nil
}

// OpenSharedReader authorizes one independent owner of an ID's data handle.
// Callers must Close it explicitly, including on cancellation. A short-lived
// request context must never revoke another owner's playback or download.
func (r *Registry) OpenSharedReader(device, fileID string, mode ReadMode, version FileVersion) (*VerifiedReader, error) {
	s, err := r.openReader(context.Background(), device, ID(fileID), mode, &version)
	if err != nil {
		return nil, err
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	if s.ctx.Err() != nil {
		return nil, FileIDExpired
	}
	s.owners++
	ctx, cancel := context.WithCancel(s.ctx)
	// In-flight reads use the grant context. Cancelling just this reader
	// makes future calls fail without aborting I/O on the shared handle.
	return &VerifiedReader{readSession: s, caller: s.ctx, done: ctx.Done(), release: sync.OnceValue(func() error {
		cancel()
		return s.releaseOwner()
	})}, nil
}

func (r *Registry) openReader(ctx context.Context, device string, t Target, mode ReadMode, expected *FileVersion) (*readSession, error) {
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
	return s, nil
}

func (r *VerifiedReader) Version() FileVersion { return r.target.version }

// ChangeTime also invalidates local caches when a writer restores LastWriteTime.
func (r *VerifiedReader) ChangeTime() int64     { return r.target.changeTime }
func (r *VerifiedReader) Done() <-chan struct{} { return r.done }

// Close ends the whole ID grant for OpenVerifiedReader except SnapshotID.
// Shared readers give up only their own reference.
func (r *VerifiedReader) Close() error { return r.release() }

func (s *readSession) check(ctx context.Context) error {
	if s.ctx.Err() != nil || ctx.Err() != nil {
		return AccessDenied
	}
	if s.snapshot {
		s.registry.mu.Lock()
		_, live := s.registry.tokens[s.fileID]
		s.registry.mu.Unlock()
		if !live {
			return FileIDExpired
		}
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
	select {
	case <-r.done:
		return 0, AccessDenied
	default:
		return r.readAt(r.caller, p, off)
	}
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
