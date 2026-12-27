package files

import (
	"bytes"
	"crypto/rand"
	"crypto/sha256"
	"io"

	"golang.org/x/sys/windows"
)

const stagePrefix = ".pane-tmp-"

// A staged tree is never addressable via a share. Keep the actual objects
// open until commit or rollback. Never recursively delete an untrusted path.
type stagedTree struct {
	copies  route
	sources route // excludes the root, already held by the request
}

func (s *stagedTree) finish(keep bool) {
	s.sources.close()
	if keep {
		s.copies.close()
		return
	}
	for i := len(s.copies.nodes) - 1; i >= 0; i-- {
		n := s.copies.nodes[i]
		n.dispose()
		n.Close()
	}
}

// Windows refuses a directory rename while a descendant is open. Retain
// the exclusive top directory, close its children immediately before the
// no-replace rename, and only reacquire matching objects on rollback.
func (s *stagedTree) publish(parent *node, name string) error {
	if err := s.sources.stable(); err != nil {
		return err
	}
	root := s.copies.nodes[0]
	children := s.copies.nodes[1:]
	for _, child := range children {
		child.Close()
	}
	s.copies.nodes = s.copies.nodes[:1]
	err := root.renameHandle(parent, name)
	if err == nil {
		return nil
	}
	dirs := map[string]*node{root.path: root}
	for _, old := range children {
		path, leaf := split(old.path)
		d := dirs[path]
		if d == nil {
			continue
		}
		n, openErr := d.open(leaf, read|del, 0, windows.FILE_OPEN, 0)
		if openErr != nil {
			continue
		}
		if !n.samePlace(old.state) {
			n.Close()
			continue
		}
		s.copies.hold(n)
		if n.dir() {
			dirs[n.path] = n
		}
	}
	return err
}

func privateACL() (*windows.SECURITY_DESCRIPTOR, error) {
	user, err := windows.GetCurrentProcessToken().GetTokenUser()
	if err != nil {
		return nil, AccessDenied
	}
	sid := user.User.Sid.String()
	acl, err := windows.SecurityDescriptorFromString("O:" + sid + "D:P(A;OICI;FA;;;" + sid + ")")
	if err != nil {
		return nil, AccessDenied
	}
	return acl, nil
}

// stageTree copies a checked snapshot in parent-before-child order. Do not
// use a path-based recursive copy, including for the emergency recovery copy.
func (v *view) stageTree(o object, tree treeInfo, parent *node, move, private bool) (*stagedTree, error) {
	var acl *windows.SECURITY_DESCRIPTOR
	if private {
		var err error
		acl, err = privateACL()
		if err != nil {
			return nil, err
		}
	}
	s := new(stagedTree)
	complete := false
	defer func() {
		if !complete {
			s.finish(false)
		}
	}()
	type pair struct{ src, dst *node }
	dirs := map[string]pair{}
	for i, expected := range tree.entries {
		if !v.current() {
			return nil, AccessDenied
		}
		src, dstParent, name := o.node, parent, ""
		if i == 0 {
			name = stagePrefix + rand.Text()
		} else {
			path, leaf := split(expected.path)
			p, ok := dirs[path]
			if !ok {
				return nil, VersionMismatch
			}
			access := uint32(read)
			if move {
				access |= del
			}
			child, err := p.src.open(leaf, access, shareRead, windows.FILE_OPEN, 0)
			if err != nil {
				return nil, wire(err)
			}
			src, dstParent, name = s.sources.hold(child), p.dst, leaf
		}
		current, err := inspect(src.File)
		if err != nil {
			return nil, err
		}
		if current.readOnlyFile() {
			return nil, AccessDenied
		}
		if current != expected {
			return nil, VersionMismatch
		}
		if current.attrs&windows.FILE_ATTRIBUTE_ENCRYPTED != 0 {
			return nil, AccessDenied
		}
		access, opt := uint32(read|windows.FILE_WRITE_DATA|del), uint32(windows.FILE_NON_DIRECTORY_FILE)
		if src.dir() {
			access, opt = list|del, windows.FILE_DIRECTORY_FILE
		}
		dst, err := dstParent.openWithACL(name, access, 0, windows.FILE_CREATE, opt, acl)
		if err != nil {
			return nil, wire(err)
		}
		s.copies.hold(dst)
		if src.dir() {
			dirs[src.path] = pair{src, dst}
			continue
		}
		size := src.version.Size
		if err := v.stage(dst, io.NewSectionReader(src.File, 0, size), size, nil); err != nil {
			return nil, err
		}
	}
	complete = true
	return s, nil
}

func (v *view) copyDirectory(o object, d destination, move bool) error {
	tree, err := v.tree(o)
	if err != nil {
		return err
	}
	s, err := v.stageTree(o, tree, d.parent, move, false)
	if err != nil {
		return err
	}
	published := false
	defer func() { s.finish(published) }()
	if err := s.copies.stable(); err != nil {
		return err
	}
	if err := v.commit(func() error {
		return s.publish(d.parent, d.name)
	}); err != nil {
		return err
	}
	published = true
	if !move {
		return nil
	}
	// Keep the original intact until the final destination tree has been
	// reopened under the retained top handle, rehashed and pinned again.
	if err := v.verifyPublished(s, d, o.path); err != nil {
		return err
	}
	return v.commit(func() error {
		if err := s.sources.stable(); err != nil {
			return err
		}
		for i := len(s.sources.nodes) - 1; i >= 0; i-- {
			n := s.sources.nodes[i]
			if err := n.dispose(); err != nil {
				return err
			}
			n.Close()
		}
		return o.dispose()
	})
}

func (v *view) verifyPublished(s *stagedTree, d destination, sourceRoot string) error {
	root := s.copies.nodes[0]
	current, err := inspect(root.File)
	if err != nil || current.path != d.parent.path+`\`+d.name || !current.version.sameObject(root.version) {
		return VersionMismatch
	}
	root.state = current
	// Source and destination have corresponding pre-order entries.
	dirs := map[string]*node{sourceRoot: root}
	for _, src := range s.sources.nodes {
		original, err := inspect(src.File)
		if err != nil {
			return err
		}
		if original.readOnlyFile() {
			return AccessDenied
		}
		if original != src.state || !src.singleStream() {
			return VersionMismatch
		}
		path, name := split(src.path)
		parent := dirs[path]
		if parent == nil {
			return VersionMismatch
		}
		dst, err := parent.open(name, read, shareRead, windows.FILE_OPEN, 0)
		if err != nil {
			return wire(err)
		}
		s.copies.hold(dst)
		if dst.dir() != src.dir() || !dst.singleStream() {
			return VersionMismatch
		}
		if src.dir() {
			dirs[src.path] = dst
			continue
		}
		if src.version.Size != dst.version.Size {
			return DigestMismatch
		}
		left, right := sha256.New(), sha256.New()
		for _, item := range []struct {
			n *node
			w io.Writer
		}{{src, left}, {dst, right}} {
			length := item.n.version.Size
			copied, err := io.Copy(&checkedWriter{v, item.w, length}, io.NewSectionReader(item.n.File, 0, length))
			if err != nil || copied != length {
				return DigestMismatch
			}
		}
		if !bytes.Equal(left.Sum(nil), right.Sum(nil)) {
			return DigestMismatch
		}
	}
	return s.copies.stable()
}
