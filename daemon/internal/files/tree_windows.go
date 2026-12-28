package files

import (
	"crypto/rand"
	"io"

	"golang.org/x/sys/windows"
)

const stagePrefix = ".pane-tmp-"

// Staged trees protect local Shell operations and recovery tests. They cannot
// provide exclusive membership against another process under this account.
// Public copy/move must never publish a tree by directory rename.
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
func (s *stagedTree) restoreBackup(parent *node, name string) error {
	if err := s.sources.stable(); err != nil {
		return err
	}
	root := s.copies.nodes[0]
	children := s.copies.nodes[1:]
	for _, child := range children {
		child.Close()
	}
	s.copies.nodes = s.copies.nodes[:1]
	err := wire(root.renameHandle(parent, name))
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

// stageBackup copies a checked snapshot in parent-before-child order.
func (v *view) stageBackup(o object, tree treeInfo, parent *node) (*stagedTree, error) {
	acl, err := privateACL()
	if err != nil {
		return nil, err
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
			child, err := p.src.open(leaf, read, shareRead, windows.FILE_OPEN, 0)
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
