package files

import (
	"crypto/rand"
	"errors"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"time"

	"golang.org/x/sys/windows"
)

type share struct {
	Share
	host   string
	root   state
	anchor *os.Root
}

type token struct {
	device, shareID, rel, path string
	version                    FileVersion
	expires                    time.Time
}

type Registry struct {
	mu         sync.Mutex
	shares     map[string]*share
	tokens     map[string]token
	readers    map[*VerifiedReader]struct{}
	generation uint64
	now        func() time.Time
	sweep      time.Time
}

func NewRegistry() *Registry {
	return &Registry{
		shares: make(map[string]*share), tokens: make(map[string]token),
		readers: make(map[*VerifiedReader]struct{}), now: time.Now,
	}
}

// Add is a host administration operation. Keep a pinned os.Root and record
// the identity found in an independent, component-by-component root walk.
func (r *Registry) Add(id, host string, p Permissions) error {
	if !opaque.MatchString(id) {
		return InvalidPath
	}
	var pins route
	defer pins.close()
	d, err := pins.root(host)
	if err != nil {
		return wire(err)
	}
	root, err := os.OpenRoot(host)
	if err != nil {
		return AccessDenied
	}
	s := &share{Share{"permissions", id, "strictest_wins", p}, host, d.state, root}
	if _, err = s.open(&pins); err != nil {
		root.Close()
		return err
	}
	r.mu.Lock()
	if _, ok := r.shares[id]; ok || r.shares == nil {
		r.mu.Unlock()
		root.Close()
		return AccessDenied
	}
	r.shares[id] = s
	r.changed(s.root.path)
	return nil
}

func (r *Registry) Remove(id string) error {
	r.mu.Lock()
	s := r.shares[id]
	if s == nil {
		r.mu.Unlock()
		return AccessDenied
	}
	delete(r.shares, id)
	r.changed(s.root.path)
	return s.anchor.Close()
}

func (r *Registry) Close() {
	r.mu.Lock()
	old := r.shares
	r.shares = nil
	r.changed("")
	for _, s := range old {
		s.anchor.Close()
	}
}

// Called locked. Mark cancellations before unlocking, then drain outstanding
// I/O without holding the registry lock. New restrictions invalidate old grants
// even when the reader entered via a different, enclosing share.
func (r *Registry) changed(root string) {
	r.generation++
	for id, t := range r.tokens {
		if root == "" || within(t.path, root) {
			delete(r.tokens, id)
		}
	}
	var closing []*VerifiedReader
	for reader := range r.readers {
		if root == "" || within(reader.target.path, root) {
			reader.cancel(AccessDenied)
			delete(r.readers, reader)
			closing = append(closing, reader)
		}
	}
	r.mu.Unlock()
	for _, reader := range closing {
		reader.closeHandle()
	}
}

func within(path, root string) bool {
	return strings.EqualFold(path, root) || len(path) > len(root) && path[len(root)] == '\\' && strings.EqualFold(path[:len(root)], root)
}

func (s *share) open(pins *route) (*node, error) {
	current, err := pins.root(s.host)
	if err != nil {
		return nil, wire(err)
	}
	if !current.samePlace(s.root) {
		return nil, AccessDenied
	}
	f, err := s.anchor.Open(".")
	if err != nil {
		return nil, AccessDenied
	}
	d, err := checked(f)
	if err != nil {
		return nil, err
	}
	pins.hold(d)
	if !d.samePlace(current.state) || !d.dir() {
		return nil, AccessDenied
	}
	return d, nil
}

func wire(err error) error {
	if errors.Is(err, os.ErrNotExist) {
		return AccessDenied
	}
	return err
}

// A request takes an immutable policy snapshot. Slow disk/pipe/Shell I/O
// never holds the registry lock. Check generation again before publishing.
type view struct {
	route
	registry   *Registry
	generation uint64
	shares     map[string]*share
	device     string
	roots      map[*share]*node
}

func (r *Registry) begin(device string) *view {
	r.mu.Lock()
	defer r.mu.Unlock()
	return &view{registry: r, generation: r.generation, shares: maps.Clone(r.shares), device: device, roots: make(map[*share]*node)}
}

func (v *view) current() bool {
	v.registry.mu.Lock()
	defer v.registry.mu.Unlock()
	return v.generation == v.registry.generation
}

func (v *view) rootOf(s *share) (*node, error) {
	if root := v.roots[s]; root != nil {
		return root, nil
	}
	d, err := s.open(&v.route)
	if err == nil {
		v.roots[s] = d
	}
	return d, err
}

// Only use normalized handle names here. For a nonexistent destination the
// canonical parent is already pinned and the operation must be create-only.
func (v *view) permissions(s *share, path string, mutation bool) (Permissions, error) {
	// Refuse even short aliases of unpublished work or private recovery files.
	if strings.Contains(strings.ToLower(path), "\\"+stagePrefix) || !within(path, s.root.path) {
		return Permissions{}, AccessDenied
	}
	p := s.Permissions
	for _, other := range v.shares {
		if mutation && within(other.root.path, path) {
			// Also disallow relocating or recycling any ancestor of a share.
			return Permissions{}, InvalidPath
		}
		if within(path, other.root.path) {
			if _, err := v.rootOf(other); err != nil {
				return Permissions{}, err
			}
			p = p.intersect(other.Permissions)
		}
	}
	return p, nil
}

// Shares omits revoked and unavailable roots. Results are advisory. Every
// operation below independently intersects permissions for the actual object.
func (r *Registry) Shares() []Share {
	v := r.begin("")
	defer v.close()
	var out []Share
	for _, id := range slices.Sorted(maps.Keys(v.shares)) {
		s := v.shares[id]
		p, err := v.permissions(s, s.root.path, false)
		if err == nil {
			desc := s.Share
			desc.Permissions = p
			out = append(out, desc)
		}
	}
	if !v.current() {
		return nil
	}
	return out
}

func (v *view) resolve(t Target, mutation bool) (*share, string, *token, error) {
	if v.device == "" {
		return nil, "", nil, AccessDenied
	}
	var bound *token
	if t.FileID != "" {
		if t.ShareID != "" || t.RelativePath != "" || !opaque.MatchString(t.FileID) {
			return nil, "", nil, InvalidPath
		}
		r := v.registry
		r.mu.Lock()
		tok, ok := r.tokens[t.FileID]
		if ok && !r.now().Before(tok.expires) {
			delete(r.tokens, t.FileID)
			ok = false
		}
		r.mu.Unlock()
		if !ok || tok.device != v.device {
			return nil, "", nil, FileIDExpired
		}
		t = Path(tok.shareID, tok.rel)
		bound = &tok
	}
	if !opaque.MatchString(t.ShareID) {
		return nil, "", nil, InvalidPath
	}
	if err := validate(t.RelativePath, mutation); err != nil {
		return nil, "", nil, err
	}
	s := v.shares[t.ShareID]
	if s == nil {
		return nil, "", nil, AccessDenied
	}
	return s, t.RelativePath, bound, nil
}

type object struct {
	*node
	owner *share
	perms Permissions
}

func (v *view) target(t Target, mutation bool, access, shareMode uint32) (object, error) {
	s, rel, tok, err := v.resolve(t, mutation)
	if err != nil {
		return object{}, err
	}
	root, err := v.rootOf(s)
	if err != nil {
		return object{}, err
	}
	// A pinned share root normally cannot be opened for DELETE. Identify it
	// first with an attributes-only handle, including through an 8.3 alias.
	// Inspect the actual mutation handle independently and require the same ID.
	var candidate *node
	if mutation && access&del != 0 {
		candidate, err = v.walk(root, rel, 0, shareAll)
		if err != nil {
			return object{}, wire(err)
		}
		if _, err := v.permissions(s, candidate.path, true); err != nil {
			return object{}, err
		}
	}
	n, err := v.walk(root, rel, access, shareMode)
	if err != nil {
		if tok != nil && errors.Is(err, os.ErrNotExist) {
			return object{}, VersionMismatch
		}
		return object{}, wire(err)
	}
	if candidate != nil && !candidate.samePlace(n.state) {
		return object{}, VersionMismatch
	}
	if tok != nil && (tok.path != n.path || !tok.version.sameObject(n.version)) {
		return object{}, VersionMismatch
	}
	if mutation {
		for _, other := range v.shares {
			if n.version.sameObject(other.root.version) {
				return object{}, InvalidPath
			}
		}
	}
	p, err := v.permissions(s, n.path, mutation)
	if err != nil {
		return object{}, err
	}
	if mutation && n.readOnly() && !n.dir() {
		return object{}, AccessDenied
	}
	return object{n, s, p}, nil
}

const tokenTTL = 2 * time.Minute

func (v *view) entry(s *share, n *node) (Entry, error) {
	r := v.registry
	id := rand.Text()
	_, name := split(n.path)
	rel := filepath.ToSlash(strings.TrimPrefix(strings.TrimPrefix(n.path, s.root.path), `\`))
	if rel == "" {
		// Never disclose the host name or return a reserved DOS name.
		name = "share-" + s.ShareID
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.generation != v.generation {
		return Entry{}, AccessDenied
	}
	now := r.now().UTC()
	if !now.Before(r.sweep) {
		r.sweep = now.Add(tokenTTL / 2)
		for k, t := range r.tokens {
			if !now.Before(t.expires) {
				delete(r.tokens, k)
			}
		}
	}
	expires := now.Add(tokenTTL)
	r.tokens[id] = token{v.device, s.ShareID, rel, n.path, n.version, expires}
	return Entry{"entry", id, expires, name, n.version, n.dir()}, nil
}

func (r *Registry) Stat(device string, t Target) (Entry, error) {
	v := r.begin(device)
	defer v.close()
	o, err := v.target(t, false, windows.FILE_READ_ATTRIBUTES, shareAll)
	if err != nil {
		return Entry{}, err
	}
	if !o.perms.Stat {
		return Entry{}, AccessDenied
	}
	return v.entry(o.owner, o.node)
}
