package store

import (
	"database/sql"
	"path/filepath"
)

type RemoteControlSettings struct {
	Enabled        bool `json:"enabled"`
	AllowInput     bool `json:"allowInput"`
	AllowClipboard bool `json:"allowClipboard"`
}

// Keep local consent separate from the pairing database. An upgraded host
// without a settings file must explicitly opt in, even with existing peers.
type RemoteControlStore struct {
	db    *sql.DB
	close func() error
}

func OpenRemoteControl(dir string) (*RemoteControlStore, error) {
	db, closeDB, err := OpenLedgerDB(filepath.Join(dir, "settings.db"))
	if err != nil {
		return nil, err
	}
	_, err = db.Exec(`
 CREATE TABLE IF NOT EXISTS remote_control_settings (
    id INTEGER PRIMARY KEY CHECK(id=1),
    enabled INTEGER NOT NULL DEFAULT 0 CHECK(enabled IN (0,1)),
    allow_input INTEGER NOT NULL DEFAULT 1 CHECK(allow_input IN (0,1)),
    allow_clipboard INTEGER NOT NULL DEFAULT 1 CHECK(allow_clipboard IN (0,1))
 ) STRICT;
 INSERT OR IGNORE INTO remote_control_settings(id) VALUES(1);`)
	if err != nil {
		closeDB()
		return nil, err
	}
	return &RemoteControlStore{db, closeDB}, nil
}

func (s *RemoteControlStore) Close() error { return s.close() }

func (s *RemoteControlStore) RemoteControlSettings() (RemoteControlSettings, error) {
	var v RemoteControlSettings
	err := s.db.QueryRow("SELECT enabled,allow_input,allow_clipboard FROM remote_control_settings WHERE id=1").Scan(&v.Enabled, &v.AllowInput, &v.AllowClipboard)
	return v, err
}

func (s *RemoteControlStore) SetRemoteControlSettings(v RemoteControlSettings) error {
	_, err := s.db.Exec("INSERT OR REPLACE INTO remote_control_settings VALUES(1,?,?,?)", v.Enabled, v.AllowInput, v.AllowClipboard)
	return err
}
