package store

import (
	"database/sql"
	"errors"
	"sync"
	"sync/atomic"
	"time"

	"pane/daemon/internal/crypto"
	"pane/daemon/internal/files"
)

type TrashTag struct {
	ID             string            `json:"id"`
	ShareID        string            `json:"shareId"`
	RelativePath   string            `json:"relativePath"`
	Name           string            `json:"name"`
	IsDirectory    bool              `json:"isDirectory"`
	Version        files.FileVersion `json:"fileVersion"`
	TaggedByDevice string            `json:"taggedByDevice"`
	TaggedAt       time.Time         `json:"taggedAt"`
}

const trashColumns = "id,share_id,relative_path,name,is_directory,file_version_json,tagged_by_device,tagged_at"

// The live device and share predicates and the upsert are one SQLite write.
// A retry refreshes the snapshot while retaining the review ID.
func (s *Store) TagTrash(device string, item TrashTag) (TrashTag, error) {
	if item.RelativePath == "" {
		return TrashTag{}, files.InvalidPath
	}
	version, err := crypto.Canonical(item.Version)
	if err != nil {
		return TrashTag{}, err
	}
	item.TaggedByDevice = device
	item.TaggedAt = time.Now().UTC()
	err = s.db.QueryRow(`INSERT INTO trash_tags (`+trashColumns+`)
 SELECT ?,share_id,?,?,?,?,device_id,? FROM devices,shares
 WHERE device_id=? AND `+active+` AND share_id=?
 ON CONFLICT(share_id,relative_path) DO UPDATE SET
 name=excluded.name,is_directory=excluded.is_directory,file_version_json=excluded.file_version_json,
 tagged_by_device=excluded.tagged_by_device,tagged_at=excluded.tagged_at
 RETURNING id`, crypto.Nonce(), item.RelativePath, item.Name, item.IsDirectory, string(version), item.TaggedAt.UnixNano(), device, item.ShareID).Scan(&item.ID)
	if errors.Is(err, sql.ErrNoRows) {
		return TrashTag{}, files.AccessDenied
	}
	if err != nil {
		return TrashTag{}, err
	}
	s.trash.invalidate()
	return item, nil
}

func scanTrash(row interface{ Scan(...any) error }) (TrashTag, error) {
	var item TrashTag
	var version []byte
	var tagged int64
	if err := row.Scan(&item.ID, &item.ShareID, &item.RelativePath, &item.Name, &item.IsDirectory, &version, &item.TaggedByDevice, &tagged); err != nil {
		return TrashTag{}, err
	}
	item.TaggedAt = time.Unix(0, tagged).UTC()
	var err error
	item.Version, err = crypto.DecodeWire[files.FileVersion](version)
	return item, err
}

func (s *Store) ListTrash() ([]TrashTag, error) {
	rows, err := s.db.Query("SELECT " + trashColumns + " FROM trash_tags ORDER BY tagged_at DESC, id")
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	items := []TrashTag{}
	for rows.Next() {
		item, err := scanTrash(rows)
		if err != nil {
			return nil, err
		}
		items = append(items, item)
	}
	return items, rows.Err()
}

func (s *Store) GetTrash(id string) (TrashTag, error) {
	return scanTrash(s.db.QueryRow("SELECT "+trashColumns+" FROM trash_tags WHERE id=?", id))
}

func (s *Store) DeleteTrash(id string) error {
	defer s.trash.invalidate()
	return changedOne(s.db.Exec("DELETE FROM trash_tags WHERE id=?", id))
}

func (s *Store) DeleteTrashByPath(shareID, relPath string) error {
	defer s.trash.invalidate()
	return changedOne(s.db.Exec("DELETE FROM trash_tags WHERE share_id=? AND relative_path=?", shareID, relPath))
}

// Each listing uses one immutable snapshot. After the first read, an empty
// trash costs one atomic load per page and no database or per-entry work.
type trashIndex struct {
	mu    sync.Mutex
	paths atomic.Pointer[files.TrashPaths]
}

func (i *trashIndex) invalidate() {
	i.mu.Lock()
	i.paths.Store(nil)
	i.mu.Unlock()
}

func (s *Store) TrashPaths() (*files.TrashPaths, error) {
	if p := s.trash.paths.Load(); p != nil {
		return p, nil
	}
	s.trash.mu.Lock()
	defer s.trash.mu.Unlock()
	if p := s.trash.paths.Load(); p != nil {
		return p, nil
	}
	rows, err := s.db.Query("SELECT share_id,relative_path,is_directory FROM trash_tags")
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	paths := new(files.TrashPaths)
	for rows.Next() {
		var share, rel string
		var dir bool
		if err := rows.Scan(&share, &rel, &dir); err != nil {
			return nil, err
		}
		paths.Add(share, rel, dir)
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	s.trash.paths.Store(paths)
	return paths, nil
}
