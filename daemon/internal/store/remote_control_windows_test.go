package store

import (
	"path/filepath"
	"testing"
)

func TestRemoteControlSettings(t *testing.T) {
	dir := t.TempDir()
	for i, want := range []RemoteControlSettings{{false, true, true, false}, {true, false, true, true}, {false, true, false, false}} {
		db, err := OpenRemoteControl(dir)
		if err != nil {
			t.Fatal(err)
		}
		got, err := db.RemoteControlSettings()
		if err != nil || got != want {
			t.Fatal(i, got, err)
		}
		if err = db.SetRemoteControlSettings(RemoteControlSettings{!got.Enabled, !got.AllowInput, i == 0, !got.AllowAudio}); err != nil {
			t.Fatal(err)
		}
		if err = db.Close(); err != nil {
			t.Fatal(err)
		}
	}
}

func TestUpgradeRemoteControlSettings(t *testing.T) {
	dir := t.TempDir()
	db, closeDB, err := OpenLedgerDB(filepath.Join(dir, "settings.db"))
	if err != nil {
		t.Fatal(err)
	}
	_, err = db.Exec(`CREATE TABLE remote_control_settings (
		id INTEGER PRIMARY KEY, enabled INTEGER NOT NULL DEFAULT 0,
		allow_input INTEGER NOT NULL DEFAULT 1, allow_clipboard INTEGER NOT NULL DEFAULT 1
	) STRICT; INSERT INTO remote_control_settings VALUES(1,1,0,1)`)
	if closeErr := closeDB(); err != nil || closeErr != nil {
		t.Fatal(err, closeErr)
	}
	for _, audio := range []bool{false, true} {
		s, err := OpenRemoteControl(dir)
		if err != nil {
			t.Fatal(err)
		}
		got, err := s.RemoteControlSettings()
		if err != nil || got != (RemoteControlSettings{Enabled: true, AllowClipboard: true, AllowAudio: audio}) {
			t.Fatal(got, err)
		}
		got.AllowAudio = true
		err = s.SetRemoteControlSettings(got)
		if closeErr := s.Close(); err != nil || closeErr != nil {
			t.Fatal(err, closeErr)
		}
	}
}
