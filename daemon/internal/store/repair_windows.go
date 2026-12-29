package store

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"

	"golang.org/x/sys/windows"
	"pane/daemon/internal/files"
)

// Only these public fields cross the local CLI and WebView boundaries. The
// reviewed, authenticated configuration stays in memory for compare-and-delete.
type UnavailableShare struct {
	ShareID            string `json:"shareId"`
	Path               string `json:"path"`
	Reason             string `json:"reason"`
	ParentShareID      string `json:"parentShareId,omitempty"`
	ParentPath         string `json:"parentPath,omitempty"`
	ParentShareWarning string `json:"parentShareWarning,omitempty"`
	reviewed           Share
}

type ShareStartupError struct {
	Unavailable []UnavailableShare `json:"unavailable"`
}

func (e *ShareStartupError) Error() string {
	return fmt.Sprintf("startup blocked by %d unavailable share(s). Reconnect the original drives or inspect with panectl share repair", len(e.Unavailable))
}

var ErrShareChanged = errors.New("unavailable share changed or recovered. Inspect again with panectl share repair")

// RestoreShares is for a fresh private registry only. The caller must discard
// it on any error. Verify every signature before touching any stored path.
func (s *Store) RestoreShares(r *files.Registry) error {
	shares, err := s.Shares()
	if err != nil {
		return err
	}
	if issues := restoreShares(r, shares); len(issues) > 0 {
		return &ShareStartupError{Unavailable: issues}
	}
	return nil
}

func restoreShares(r *files.Registry, shares []Share) []UnavailableShare {
	var issues []UnavailableShare
	for _, share := range shares {
		reason := r.RestoreGranted(share.ID, share.Path, share.Permissions, share.Grant, share.Root)
		if reason != "" {
			issues = append(issues, UnavailableShare{ShareID: share.ID, Path: share.Path, Reason: reason, reviewed: share})
		}
	}
	// A covering share may sort after the failed one.
	for i := range issues {
		u := &issues[i]
		u.ParentShareID, u.ParentPath = r.CoveringShare(u.Path)
		if u.ParentShareID != "" {
			u.ParentShareWarning = fmt.Sprintf("Forgetting this share may expose its path through parent share %s (%s).", u.ParentShareID, u.ParentPath)
		}
	}
	return issues
}

// RepairShares never opens a listener, initializes a missing store or runs a
// migration. Pass nil to inspect, or a specific previously inspected issue to
// forget. A stale UI cannot remove a replacement grant with the same name.
func RepairShares(dir string, forget *UnavailableShare) ([]UnavailableShare, error) {
	if dir == "" {
		return nil, errPrivateStore
	}
	dir, err := filepath.Abs(dir)
	if err != nil {
		return nil, err
	}
	path := filepath.Join(dir, "host.db")
	anchor, err := userAnchor(path)
	if err != nil {
		return nil, err
	}
	if err = anchor.prepareDirectory(false); err != nil {
		return nil, err
	}
	if info, err := os.Lstat(path); err != nil || !info.Mode().IsRegular() {
		return nil, errPrivateStore
	}
	h, err := lockLedger(filepath.Join(dir, "operations.db"))
	if err != nil {
		return nil, fmt.Errorf("cannot lock the data directory (%w). Close the daemon or other repair first", err)
	}
	defer windows.CloseHandle(h)
	r := files.NewRegistry()
	defer r.Close()
	if err = r.Protect(dir); err != nil {
		return nil, err
	}
	s, err := connect(path, "rw")
	if err != nil {
		return nil, err
	}
	defer s.Close()
	tx, err := s.db.Begin()
	if err != nil {
		return nil, err
	}
	defer tx.Rollback()
	if err = s.verifyHost(tx, anchor, false); err != nil {
		return nil, err
	}
	shares, err := s.shares(tx)
	if err != nil {
		return nil, err
	}
	issues := restoreShares(r, shares)
	if forget == nil {
		return issues, nil
	}
	for i, issue := range issues {
		// Equality includes the entire signed config, grant, root identity,
		// permissions and the current parent warning. A live root is absent.
		if issue != *forget || issue.ShareID == "" {
			continue
		}
		if err = changedOne(tx.Exec("DELETE FROM shares WHERE share_id=? COLLATE BINARY", issue.ShareID)); err != nil {
			return nil, err
		}
		if err = tx.Commit(); err != nil {
			return nil, err
		}
		return append(issues[:i], issues[i+1:]...), nil
	}
	return nil, ErrShareChanged
}
