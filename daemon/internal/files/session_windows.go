package files

import (
	"context"
	"strings"
	"sync"
	"time"

	"golang.org/x/sys/windows"
)

// Only an actual read pins a data handle. Listings and metadata tokens
// neither consume a slot nor block a subsequent rename.
const maxReadSessions = 64

type readSession struct {
	registry       *Registry
	target         *node
	device, fileID string // fileID is empty for a path-only stream
	sequence       uint64
	expires        time.Time
	timer          *time.Timer
	ctx            context.Context
	cancel         context.CancelFunc
	mu             sync.Mutex // serializes inspection, reads and final handle closure
	closed         bool
	owners         int // shared readers, protected by registry.mu
}

// Only the final shared reader retires the grant. Explicit revocation,
// eviction, expiry and failed version checks still invalidate every owner.
func (s *readSession) releaseOwner() error {
	s.registry.mu.Lock()
	s.owners--
	if s.owners != 0 {
		s.registry.mu.Unlock()
		return nil
	}
	s.retireLocked()
	s.registry.mu.Unlock()
	return s.closeHandle()
}

// Release invalidates an opaque ID, including all its streams and ranges.
// No retired ID can fall back to opening its saved relative path.
func (r *Registry) Release(device, fileID string) error {
	r.mu.Lock()
	t, ok := r.tokens[fileID]
	if !ok || device == "" || device != t.device {
		r.mu.Unlock()
		return FileIDExpired
	}
	return r.dropLocked(fileID, t)
}

// Called with r.mu held. Always unlocks before draining an active read.
func (r *Registry) dropLocked(fileID string, t token) error {
	if t.session == nil {
		delete(r.tokens, fileID)
		r.mu.Unlock()
		return nil
	}
	t.session.retireLocked()
	r.mu.Unlock()
	return t.session.closeHandle()
}

// Cancellation and token invalidation are atomic with respect to acquiring
// a new session. Keep the session in readers until its handle has closed,
// so a racing Registry.Close can also wait for it.
func (s *readSession) retireLocked() {
	if s.timer != nil {
		s.timer.Stop()
	}
	if s.fileID != "" {
		delete(s.registry.tokens, s.fileID)
	}
	s.cancel()
}

func (s *readSession) close() error {
	s.registry.mu.Lock()
	s.retireLocked()
	s.registry.mu.Unlock()
	return s.closeHandle()
}

func (s *readSession) closeHandle() error {
	if conn, err := s.target.SyscallConn(); err == nil {
		_ = conn.Control(func(fd uintptr) { _ = windows.CancelIoEx(windows.Handle(fd), nil) })
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.closed {
		return nil
	}
	s.closed = true
	err := s.target.Close()
	s.registry.mu.Lock()
	delete(s.registry.readers, s)
	s.registry.mu.Unlock()
	return err
}

// A token always records its canonical relative path. Re-walk and authorize
// its ancestors on every range request, without opening the leaf again.
// The leaf's identity, canonical name and version are checked on its pin.
func (v *view) checkParent(owner *share, t *token, op operation) error {
	root, err := v.rootOf(owner)
	if err != nil {
		return err
	}
	dir := ""
	if i := strings.LastIndexByte(t.rel, '/'); i >= 0 {
		dir = t.rel[:i]
	}
	parent, err := v.walkChecked(root, dir, windows.FILE_TRAVERSE, shareRW, v.descend(owner, op))
	if err != nil {
		return wire(err)
	}
	want, _ := split(t.path)
	if !parent.dir() || parent.path != want {
		return VersionMismatch
	}
	return v.descend(owner, op)(parent)
}

func (v *view) acquire(ctx context.Context, t Target, op operation, expected *FileVersion) (*readSession, error) {
	owner, rel, tok, err := v.resolve(t, op)
	if err != nil {
		return nil, err
	}
	if ctx.Err() != nil {
		if tok != nil {
			v.registry.Release(v.device, t.FileID)
		}
		return nil, AccessDenied
	}
	if tok != nil && tok.session != nil {
		s := tok.session
		if err := v.checkParent(owner, tok, op); err != nil {
			s.close()
			return nil, err
		}
		if expected != nil && *expected != s.target.version {
			return nil, VersionMismatch
		}
		return s, nil
	}
	o, err := v.openTarget(owner, rel, tok, op, read, shareRead)
	if err != nil {
		return nil, err
	}
	if o.dir() {
		return nil, AccessDenied
	}
	if expected != nil && o.version != *expected {
		return nil, VersionMismatch
	}
	return v.pin(ctx, t.FileID, o.node)
}

// Concurrent first reads may finish validation together. Install exactly one
// pin under the policy lock and let the losing request close its own handle.
func (v *view) pin(ctx context.Context, id string, n *node) (*readSession, error) {
	r := v.registry
	for {
		r.mu.Lock()
		if v.policy.Err() != nil || ctx.Err() != nil {
			r.mu.Unlock()
			if id != "" && ctx.Err() != nil {
				r.Release(v.device, id)
			}
			return nil, AccessDenied
		}
		t, ok := r.tokens[id]
		now := r.now()
		if id != "" {
			if !ok || t.device != v.device {
				r.mu.Unlock()
				return nil, FileIDExpired
			}
			if !now.Before(t.expires) {
				r.dropLocked(id, t)
				return nil, FileIDExpired
			}
			if t.session != nil {
				r.mu.Unlock()
				return t.session, nil
			}
		}
		// Evict the oldest grant before installing another one. Draining
		// happens outside the lock, so recheck policy and ID on return.
		if len(r.readers) >= maxReadSessions {
			var oldest *readSession
			for s := range r.readers {
				if oldest == nil || s.sequence < oldest.sequence {
					oldest = s
				}
			}
			oldest.retireLocked()
			r.mu.Unlock()
			oldest.closeHandle()
			continue
		}
		r.nextSession++
		lifetime, cancel := context.WithCancel(context.Background())
		s := &readSession{registry: r, target: n, device: v.device, fileID: id,
			sequence: r.nextSession, ctx: lifetime, cancel: cancel}
		v.detach(n)
		r.readers[s] = struct{}{}
		if id != "" {
			t.session = s
			r.tokens[id] = t
			s.expires = t.expires
			s.timer = time.AfterFunc(t.expires.Sub(now), func() { s.close() })
		}
		r.mu.Unlock()
		return s, nil
	}
}
