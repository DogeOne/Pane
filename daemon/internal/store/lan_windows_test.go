package store

import (
	"database/sql"
	"errors"
	"path/filepath"
	"testing"

	"pane/daemon/internal/crypto"
	"pane/daemon/internal/files"
)

func TestUpdateSharePermissions(t *testing.T) {
	db, err := OpenHost(filepath.Join(t.TempDir(), "host.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	add(t, db, "phone")
	share := Share{ID: "movies", Grant: crypto.Nonce(), Path: t.TempDir(), Permissions: files.Permissions{Preview: true},
		Root: files.FileVersion{VolumeSerial: 1 << 63, FileID: "root", MtimeUnixNano: 123}}
	if err = db.AddShare(share); err != nil {
		t.Fatal(err)
	}
	if _, err = db.UpdateSharePermissions(share.ID, files.Permissions{}); !errors.Is(err, files.AccessDenied) {
		t.Fatal("accepted empty permissions", err)
	}
	if got, err := db.GetShare(share.ID); err != nil || got != share {
		t.Fatal("rejected edit changed signed share", got, err)
	}
	v := files.FileVersion{VolumeSerial: 1 << 63, FileID: "clip", Size: 8000}
	tag, err := db.TagTrash("phone", TrashTag{ShareID: share.ID, RelativePath: "clip.mp4", Name: "clip.mp4", Version: v})
	if err != nil {
		t.Fatal(err)
	}
	if err = db.SaveProgress("phone", Progress{ShareID: share.ID, RelativePath: tag.RelativePath, Version: v, Position: 50, Duration: 100}); err != nil {
		t.Fatal(err)
	}
	progress, err := db.Progress("phone", share.ID, tag.RelativePath)
	if err != nil {
		t.Fatal(err)
	}
	share.Permissions = files.Permissions{Recycle: true}
	if got, err := db.UpdateSharePermissions(share.ID, share.Permissions); err != nil || got != share {
		t.Fatal("update changed share identity", got, err)
	}
	if got, err := db.GetShare(share.ID); err != nil || got != share {
		t.Fatal("invalid signed row", got, err)
	}
	if got, err := db.GetTrash(tag.ID); err != nil || got != tag {
		t.Fatal("trash tag changed", got, err)
	}
	if got, err := db.Progress("phone", share.ID, tag.RelativePath); err != nil || got != progress {
		t.Fatal("playback progress changed", got, err)
	}
	if _, err = db.UpdateSharePermissions("missing", share.Permissions); !errors.Is(err, sql.ErrNoRows) {
		t.Fatal("updated unknown share", err)
	}
	if _, err = db.db.Exec("UPDATE shares SET approval='' WHERE share_id=?", share.ID); err != nil {
		t.Fatal(err)
	}
	if _, err = db.UpdateSharePermissions(share.ID, files.Permissions{Browse: true}); !errors.Is(err, crypto.ErrProtection) {
		t.Fatal("re-signed a tampered row", err)
	}
	if _, err = db.GetShare(share.ID); !errors.Is(err, crypto.ErrProtection) {
		t.Fatal("invalid signature overwritten", err)
	}
}
