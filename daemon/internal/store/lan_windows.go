package store

import (
	"database/sql"
	"errors"
	"io"
	"os"
	"path/filepath"
	"time"

	"pane/daemon/internal/crypto"
	"pane/daemon/internal/files"
)

type Device struct {
	DeviceID    string     `json:"deviceId"`
	Fingerprint string     `json:"fingerprint"`
	Status      string     `json:"status"`
	PairedAt    time.Time  `json:"pairedAt"`
	RevokedAt   *time.Time `json:"revokedAt,omitempty"`
}

func (s *Store) Devices() ([]Device, error) {
	rows, err := s.db.Query("SELECT device_id,fingerprint,status,paired_at,revoked_at FROM devices ORDER BY device_id")
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var devices []Device
	for rows.Next() {
		var d Device
		var paired int64
		var revoked sql.NullInt64
		if err = rows.Scan(&d.DeviceID, &d.Fingerprint, &d.Status, &paired, &revoked); err != nil {
			return nil, err
		}
		if !crypto.ValidID(d.DeviceID) || !crypto.ValidDigest(d.Fingerprint) {
			return nil, crypto.ErrIdentity
		}
		d.PairedAt = time.Unix(0, paired).UTC()
		if revoked.Valid {
			t := time.Unix(0, revoked.Int64).UTC()
			d.RevokedAt = &t
		}
		devices = append(devices, d)
	}
	return devices, rows.Err()
}

type Share struct {
	ID          string            `json:"shareId"`
	Grant       string            `json:"grant,omitempty"`
	Path        string            `json:"path"`
	Permissions files.Permissions `json:"permissions"`
	Root        files.FileVersion `json:"root"`
}

func shareApproval(config []byte) []byte {
	return append([]byte("pane/v1/store/share\x00"), config...)
}

func (s *Store) AddShare(c Share) error {
	raw, err := crypto.Canonical(c)
	if err != nil {
		return err
	}
	_, err = s.db.Exec("INSERT INTO shares VALUES(?,?,?)", c.ID, raw, s.identity.Sign(shareApproval(raw)))
	return err
}

func (s *Store) readShare(row interface{ Scan(...any) error }) (Share, error) {
	var id, signature string
	var raw []byte
	if err := row.Scan(&id, &raw, &signature); err != nil {
		return Share{}, err
	}
	c, err := crypto.DecodeWire[Share](raw)
	if err != nil || id != c.ID || !crypto.Verify(s.identity.SPKI(), shareApproval(raw), signature) {
		return Share{}, crypto.ErrProtection
	}
	return c, nil
}

func (s *Store) GetShare(id string) (Share, error) {
	return s.readShare(s.db.QueryRow("SELECT share_id,config,approval FROM shares WHERE share_id=?", id))
}

// UpdateSharePermissions verifies and re-signs the same grant in one transaction.
// Replacing the row would fire the share removal triggers and discard history.
func (s *Store) UpdateSharePermissions(id string, perms files.Permissions) (Share, error) {
	if perms == (files.Permissions{}) {
		return Share{}, files.AccessDenied
	}
	tx, err := s.db.Begin()
	if err != nil {
		return Share{}, err
	}
	defer tx.Rollback()
	c, err := s.readShare(tx.QueryRow("SELECT share_id,config,approval FROM shares WHERE share_id=?", id))
	if err != nil {
		return Share{}, err
	}
	c.Permissions = perms
	raw, err := crypto.Canonical(c)
	if err != nil {
		return Share{}, err
	}
	if err = changedOne(tx.Exec("UPDATE shares SET config=?,approval=? WHERE share_id=?", raw, s.identity.Sign(shareApproval(raw)), id)); err != nil {
		return Share{}, err
	}
	if err = tx.Commit(); err != nil {
		return Share{}, err
	}
	return c, nil
}

func (s *Store) Shares() ([]Share, error) {
	return s.shares(s.db)
}

func (s *Store) shares(q interface {
	Query(string, ...any) (*sql.Rows, error)
}) ([]Share, error) {
	rows, err := q.Query("SELECT share_id,config,approval FROM shares ORDER BY share_id")
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var result []Share
	for rows.Next() {
		c, err := s.readShare(rows)
		if err != nil {
			return nil, err
		}
		result = append(result, c)
	}
	return result, rows.Err()
}

func changedOne(r sql.Result, err error) error {
	if err != nil {
		return err
	}
	n, err := r.RowsAffected()
	if err != nil {
		return err
	}
	if n != 1 {
		return files.AccessDenied
	}
	return nil
}

func (s *Store) RemoveShare(id string) error {
	defer s.trash.invalidate()
	return changedOne(s.db.Exec("DELETE FROM shares WHERE share_id=?", id))
}

type Progress struct {
	ShareID      string            `json:"shareId"`
	RelativePath string            `json:"relativePath"`
	Version      files.FileVersion `json:"fileVersion"`
	Position     int64             `json:"positionMs"`
	Duration     int64             `json:"durationMs"`
}
type SavedProgress struct {
	Progress
	UpdatedAt time.Time `json:"updatedAt"`
}

// The live device and share predicates run in the same SQLite statement as
// the write. A late request cannot resurrect a revoked device's history.
func (s *Store) SaveProgress(device string, p Progress) error {
	if p.Duration <= 0 || p.Duration > crypto.MaxSafeInteger || p.Position < 0 || p.Position > p.Duration || p.RelativePath == "" {
		return crypto.ErrWire
	}
	version, err := crypto.Canonical(p.Version)
	if err != nil {
		return err
	}
	return changedOne(s.db.Exec(`INSERT INTO playback_progress
 SELECT device_id,share_id,?,?,?,?,? FROM devices,shares WHERE device_id=? AND status='active' AND share_id=?
 ON CONFLICT(device_id,share_id,relative_path) DO UPDATE SET
 file_version_json=excluded.file_version_json,position_ms=excluded.position_ms,
 duration_ms=excluded.duration_ms,updated_at=excluded.updated_at`,
		p.RelativePath, version, p.Position, p.Duration, time.Now().UnixNano(), device, p.ShareID))
}

func (s *Store) Progress(device, share, rel string) (SavedProgress, error) {
	var p SavedProgress
	var version []byte
	var updated int64
	err := s.db.QueryRow(`SELECT file_version_json, position_ms,duration_ms,updated_at FROM playback_progress
 WHERE device_id=? AND share_id=? AND relative_path=?`, device, share, rel).Scan(&version, &p.Position, &p.Duration, &updated)
	if err != nil {
		return p, err
	}
	p.Version, err = crypto.DecodeWire[files.FileVersion](version)
	p.ShareID, p.RelativePath, p.UpdatedAt = share, rel, time.Unix(0, updated).UTC()
	return p, err
}

// The bootstrap record has its own protected DACL even if moved away
// from the private directory. Publish it only after a complete write.
func WriteAdmin(dir string, data []byte) error {
	name := filepath.Join(dir, "admin.json")
	a, err := prepareAnchor(name)
	if err != nil {
		return err
	}
	a.path = name + "." + crypto.Nonce()
	f, err := a.file(true)
	if err != nil {
		return err
	}
	_, err = f.Write(data)
	err = errors.Join(err, f.Close())
	if err == nil {
		err = os.Rename(a.path, name)
	}
	if err != nil {
		_ = os.Remove(a.path)
	}
	return err
}

func ReadAdmin(dir string) ([]byte, error) {
	name := filepath.Join(dir, "admin.json")
	a, err := userAnchor(name)
	if err != nil {
		return nil, err
	}
	a.path = name
	f, err := a.file(false)
	if err != nil {
		return nil, err
	}
	defer f.Close()
	return io.ReadAll(io.LimitReader(f, 4096))
}
