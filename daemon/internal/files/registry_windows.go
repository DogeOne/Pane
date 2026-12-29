package files

import (
	"context"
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
	host     string
	grant    string
	root     state
	anchor   *os.Root
	lifetime context.Context
	revoke   context.CancelFunc
}

type token struct {
	device, shareID, rel, path string
	version                    FileVersion
	changeTime                 int64
	previewOnly                bool
	expires                    time.Time
	session                    *readSession // attached once, on the first continuous read
}

type devicePolicy struct {
	ctx    context.Context
	cancel context.CancelFunc
}

type Registry struct {
	mu          sync.Mutex
	shares      map[string]*share
	blocked     map[string]bool
	tokens      map[string]token
	readers     map[*readSession]struct{}
	nextSession uint64
	policies    map[string]devicePolicy
	now         func() time.Time
	sweep       time.Time
	epoch       context.Context
	endEpoch    context.CancelFunc
}

func NewRegistry() *Registry {
	epoch, cancel := context.WithCancel(context.Background())
	return &Registry{
		epoch: epoch, endEpoch: cancel,
		policies: make(map[string]devicePolicy),
		shares:   make(map[string]*share), tokens: make(map[string]token),
		readers: make(map[*readSession]struct{}), now: time.Now,
	}
}

// Add is a host administration operation. Keep a pinned os.Root and record
// the identity found in an independent, component-by-component root walk.
func (r *Registry) Add(id, host string, p Permissions) error {
	return r.AddChecked(id, host, p, nil)
}

// Protect hides the daemon's own tree, including from a share of the
// containing volume. The empty key cannot be addressed by a client.
func (r *Registry) Protect(host string) error {
	return wire(r.add("", host, Permissions{}, "", nil))
}

// AddChecked verifies or persists the pinned root before publishing it.
func (r *Registry) AddChecked(id, host string, p Permissions, check func(FileVersion) error) error {
	return r.AddGranted(id, host, p, rand.Text(), check)
}

// AddGranted restores the signed grant ID across restarts. A new grant for
// the same directory and share name must not revive earlier receipts.
func (r *Registry) AddGranted(id, host string, p Permissions, grant string, check func(FileVersion) error) error {
	if !opaque.MatchString(id) {
		return InvalidPath
	}
	return wire(r.add(id, host, p, grant, check))
}

// RestoreGranted preserves local diagnostics that the wire boundary hides.
// Check the original object under the same pins used for registration.
func (r *Registry) RestoreGranted(id, host string, p Permissions, grant string, expected FileVersion) string {
	if !opaque.MatchString(id) {
		return "invalid_root"
	}
	err := r.add(id, host, p, grant, func(root FileVersion) error {
		if !root.sameObject(expected) {
			return VersionMismatch
		}
		return nil
	})
	switch {
	case err == nil:
		return ""
	case errors.Is(err, os.ErrNotExist):
		return "missing"
	case errors.Is(err, VersionMismatch):
		return "replaced"
	case errors.Is(err, AccessDenied):
		return "access_denied"
	default:
		return "invalid_root"
	}
}

// CoveringShare is advisory only. A missing leaf can still have a pinned
// ancestor identified by its long name, even through a drive or 8.3 alias.
func (r *Registry) CoveringShare(host string) (id, path string) {
	var pins route
	defer pins.close()
	_, _ = pins.root(host)
	var ancestor string
	if n := len(pins.nodes); n > 0 {
		ancestor = pins.nodes[n-1].path
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	longest := 0
	for key, s := range r.shares {
		if key == "" || len(s.root.path) < longest || len(s.root.path) == longest && key > id {
			continue
		}
		if within(ancestor, s.root.path) || within(filepath.Clean(host), strings.TrimSuffix(filepath.Clean(s.host), `\`)) {
			id, path, longest = key, s.host, len(s.root.path)
		}
	}
	return id, path
}

func (r *Registry) add(id, host string, p Permissions, grant string, check func(FileVersion) error) error {
	var pins route
	defer pins.close()
	d, err := pins.root(host)
	if err != nil {
		return err
	}
	root, err := os.OpenRoot(host)
	if err != nil {
		return AccessDenied
	}
	s := &share{Share: Share{"permissions", id, "strictest_wins", p}, host: host, grant: grant, root: d.state, anchor: root}
	if _, err = s.open(&pins); err != nil {
		root.Close()
		return err
	}
	r.mu.Lock()
	private := r.shares[""]
	if _, ok := r.shares[id]; ok || r.shares == nil || private != nil && within(s.root.path, private.root.path) {
		r.mu.Unlock()
		root.Close()
		return AccessDenied
	}
	if check != nil {
		if err = check(d.version); err != nil {
			r.mu.Unlock()
			root.Close()
			return err
		}
	}
	s.lifetime, s.revoke = context.WithCancel(context.Background())
	r.shares[id] = s
	r.changed(s.root.path, "")
	return nil
}

// UpdatePermissions publishes a new policy only after persistence succeeds.
// Existing views hold pointers to the old policy and read it without r.mu.
func (r *Registry) UpdatePermissions(id string, p Permissions, persist func() error) error {
	r.mu.Lock()
	current := r.shares[id]
	if id == "" || current == nil {
		r.mu.Unlock()
		return AccessDenied
	}
	if persist != nil {
		if err := persist(); err != nil {
			r.mu.Unlock()
			return err
		}
	}
	s := *current // retain the root pin and grant across policy snapshots
	s.Permissions = p
	r.shares[id] = &s
	r.changed(s.root.path, "")
	return nil
}

func (r *Registry) Remove(id string) error {
	if id == "" {
		return AccessDenied
	}
	r.mu.Lock()
	s := r.shares[id]
	if s == nil {
		r.mu.Unlock()
		return AccessDenied
	}
	delete(r.shares, id)
	s.revoke()
	r.changed(s.root.path, "")
	return s.anchor.Close()
}

func (r *Registry) Close() error {
	r.mu.Lock()
	old := r.shares
	for _, s := range old {
		s.revoke()
	}
	r.shares = nil
	r.changed("", "")
	var err error
	for _, s := range old {
		err = errors.Join(err, s.anchor.Close())
	}
	return err
}

// RevokeDevice invalidates existing grants and pending requests. The caller
// authenticates new requests and must refuse a device whose pairing ended.
func (r *Registry) RevokeDevice(device string) {
	if device == "" {
		return
	}
	r.mu.Lock()
	r.changed("", device)
}

// BlockDevice also rejects late starts from already dispatched requests.
// Store tombstones prevent an ID from ever being paired again.
func (r *Registry) BlockDevice(device string) {
	if device == "" {
		return
	}
	r.mu.Lock()
	if r.blocked == nil {
		r.blocked = make(map[string]bool)
	}
	r.blocked[device] = true
	r.changed("", device)
}

// Called locked. Cancel before unlocking, then drain outstanding I/O outside
// the registry lock. A covering share can invalidate another share's grants.
func (r *Registry) changed(root, device string) {
	if device == "" {
		// Overlapping roots can affect every device's effective permissions.
		r.endEpoch()
		clear(r.policies)
		if r.shares != nil {
			r.epoch, r.endEpoch = context.WithCancel(context.Background())
		}
	} else if p, ok := r.policies[device]; ok {
		p.cancel()
		delete(r.policies, device)
	}
	match := func(path, owner string) bool {
		return (device == "" || device == owner) && (root == "" || within(path, root))
	}
	for id, t := range r.tokens {
		if match(t.path, t.device) {
			delete(r.tokens, id)
		}
	}
	var closing []*readSession
	for session := range r.readers {
		if match(session.target.path, session.device) {
			session.retireLocked()
			closing = append(closing, session)
		}
	}
	r.mu.Unlock()
	for _, session := range closing {
		session.closeHandle()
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
	if err == errNameCollision || errors.Is(err, os.ErrNotExist) {
		return AccessDenied
	}
	return err
}

// A request takes an immutable policy snapshot. Slow disk/pipe/Shell I/O
// never holds the registry lock. Check the device policy before publishing.
type view struct {
	route
	request  context.Context
	registry *Registry
	policy   context.Context
	shares   map[string]*share
	device   string
	roots    map[*share]*node
}

func (r *Registry) begin(device string) *view {
	r.mu.Lock()
	defer r.mu.Unlock()
	policy := r.policyLocked(device)
	if r.blocked[device] {
		device = ""
	}
	return &view{registry: r, policy: policy, shares: maps.Clone(r.shares), device: device, roots: make(map[*share]*node)}
}

func (r *Registry) policyLocked(device string) context.Context {
	if device == "" {
		return r.epoch
	}
	p, ok := r.policies[device]
	if !ok {
		p.ctx, p.cancel = context.WithCancel(r.epoch)
		if r.blocked[device] {
			p.cancel()
		}
		r.policies[device] = p
	}
	return p.ctx
}

func (v *view) current() bool {
	v.registry.mu.Lock()
	defer v.registry.mu.Unlock()
	return v.policy.Err() == nil && (v.request == nil || v.request.Err() == nil)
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
		if id == "" {
			continue
		}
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

func (v *view) resolve(t Target, op operation) (*share, string, *token, error) {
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
			r.dropLocked(t.FileID)
			return nil, "", nil, FileIDExpired
		}
		r.mu.Unlock()
		if !ok || tok.device != v.device {
			return nil, "", nil, FileIDExpired
		}
		if tok.previewOnly && op != preview {
			return nil, "", nil, AccessDenied
		}
		t = Path(tok.shareID, tok.rel)
		bound = &tok
	}
	if !opaque.MatchString(t.ShareID) {
		return nil, "", nil, InvalidPath
	}
	s := v.shares[t.ShareID]
	if s == nil {
		return nil, "", nil, AccessDenied
	}
	if err := validate(t.RelativePath, op.mutation()); err != nil {
		// A malformed leaf must not bypass a denied parent. walkChecked
		// validates each segment before the kernel can see it. Keep the
		// lexical error even if an authorized prefix does not exist.
		if err == ADS || err == ReservedDOSDevice {
			root, rootErr := v.rootOf(s)
			if rootErr != nil {
				return nil, "", nil, AccessDenied
			}
			if _, walkErr := v.walkChecked(root, t.RelativePath, 0, shareAll, v.descend(s, op)); walkErr == AccessDenied {
				return nil, "", nil, AccessDenied
			}
		}
		return nil, "", nil, err
	}
	return s, t.RelativePath, bound, nil
}

type object struct {
	*node
	owner *share
}

type operation uint8

const (
	browse operation = iota
	search
	resolveHit
	stat
	preview
	download
	upload
	organize
	recycle
)

func (op operation) mutation() bool { return op == organize || op == recycle || op == upload }

func (op operation) allowed(p Permissions) bool {
	switch op {
	case browse:
		return p.Browse
	case search, resolveHit:
		return p.Search
	case stat:
		return p.Stat
	case preview:
		return p.Preview
	case download:
		return p.Download
	case upload:
		return p.Upload
	case organize:
		return p.Organize
	case recycle:
		return p.Recycle
	}
	return false
}

// Only open a child after its canonical parent has admitted this operation.
// Guard both passes of a delete-capable open and both mutation endpoints.
func (v *view) descend(s *share, op operation) func(*node) error {
	return func(d *node) error {
		p, err := v.permissions(s, d.path, false)
		if err != nil {
			return err
		}
		if !op.allowed(p) || (op == resolveHit && !p.Browse) || !v.current() {
			return AccessDenied
		}
		return nil
	}
}

func (v *view) target(t Target, op operation, access, shareMode uint32) (object, error) {
	s, rel, tok, err := v.resolve(t, op)
	if err != nil {
		return object{}, err
	}
	// Identify pinned share roots before requesting DELETE, even via an
	// alias. The mutation handle must independently pass the same checks.
	if op.mutation() && access&del != 0 {
		candidate, err := v.openTarget(s, rel, tok, op, 0, shareAll)
		if err != nil {
			return object{}, err
		}
		return v.reopenForDelete(candidate, op, access, shareMode)
	}
	return v.openTarget(s, rel, tok, op, access, shareMode)
}

func (v *view) reopenForDelete(o object, op operation, access, shareMode uint32) (object, error) {
	expected := token{path: o.path, version: o.version, changeTime: o.changeTime}
	return v.openTarget(o.owner, o.owner.relative(o.path), &expected, op, access, shareMode)
}

func (v *view) openTarget(s *share, rel string, tok *token, op operation, access, shareMode uint32) (object, error) {
	mutation := op.mutation()
	root, err := v.rootOf(s)
	if err != nil {
		return object{}, err
	}
	n, err := v.walkChecked(root, rel, access, shareMode, v.descend(s, op))
	if err != nil {
		if tok != nil && errors.Is(err, os.ErrNotExist) {
			return object{}, VersionMismatch
		}
		return object{}, wire(err)
	}
	if tok != nil && (tok.path != n.path || !tok.version.sameObject(n.version) ||
		!n.dir() && (tok.version != n.version || tok.changeTime != n.changeTime)) {
		return object{}, VersionMismatch
	}
	if mutation {
		for _, other := range v.shares {
			if n.version.sameObject(other.root.version) {
				if op == organize && other.ShareID == "" {
					return object{}, AccessDenied
				}
				return object{}, InvalidPath
			}
		}
	}
	p, err := v.permissions(s, n.path, mutation)
	// A share root itself is invalid. Refuse to relocate a containing
	// directory without disclosing a nested share or the private root.
	if err == InvalidPath && op == organize && n.dir() {
		return object{}, AccessDenied
	}
	if err != nil {
		return object{}, err
	}
	if !op.allowed(p) || mutation && n.readOnlyFile() {
		return object{}, AccessDenied
	}
	return object{n, s}, nil
}

const tokenTTL = 2 * time.Minute

func (v *view) entry(s *share, n state) (Entry, error) {
	return v.issue(s, n, false)
}

func (v *view) issue(s *share, n state, previewOnly bool) (Entry, error) {
	r := v.registry
	id := rand.Text()
	_, name := split(n.path)
	rel := s.relative(n.path)
	if rel == "" {
		// Never disclose the host name or return a reserved DOS name.
		name = "share-" + s.ShareID
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	if v.policy.Err() != nil {
		return Entry{}, AccessDenied
	}
	now := r.now().UTC()
	if !now.Before(r.sweep) {
		r.sweep = now.Add(tokenTTL / 2)
		for k, t := range r.tokens {
			// A pinned token has its own timer and must be closed on expiry.
			if t.session == nil && !now.Before(t.expires) {
				delete(r.tokens, k)
			}
		}
	}
	expires := now.Add(tokenTTL)
	r.tokens[id] = token{device: v.device, shareID: s.ShareID, rel: rel, path: n.path,
		version: n.version, changeTime: n.changeTime, expires: expires, previewOnly: previewOnly}
	return Entry{"entry", id, expires, name, n.version, n.dir()}, nil
}

func (r *Registry) Stat(device string, t Target) (Entry, error) {
	v := r.begin(device)
	defer v.close()
	o, err := v.target(t, stat, windows.FILE_READ_ATTRIBUTES, shareAll)
	if err != nil {
		return Entry{}, err
	}
	return v.entry(o.owner, o.state)
}
