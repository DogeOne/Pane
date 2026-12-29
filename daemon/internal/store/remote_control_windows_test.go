package store

import "testing"

func TestRemoteControlSettings(t *testing.T) {
	dir := t.TempDir()
	for i, want := range []RemoteControlSettings{{false, true, true}, {true, false, true}, {false, true, false}} {
		db, err := OpenRemoteControl(dir)
		if err != nil {
			t.Fatal(err)
		}
		got, err := db.RemoteControlSettings()
		if err != nil || got != want {
			t.Fatal(i, got, err)
		}
		if err = db.SetRemoteControlSettings(RemoteControlSettings{!got.Enabled, !got.AllowInput, i == 0}); err != nil {
			t.Fatal(err)
		}
		if err = db.Close(); err != nil {
			t.Fatal(err)
		}
	}
}
