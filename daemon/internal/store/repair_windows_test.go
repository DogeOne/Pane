package store

import (
	"errors"
	"os"
	"path/filepath"
	"testing"

	"golang.org/x/sys/windows"
	"pane/daemon/internal/crypto"
	"pane/daemon/internal/files"
)

func TestRepairRequiresFreshAuthenticatedReview(t *testing.T) {
	for _, change := range []string{"grant", "root", "approval", "other approval", "anchor", "lock"} {
		t.Run(change, func(t *testing.T) {
			dir := t.TempDir()
			path := filepath.Join(dir, "host.db")
			s, err := OpenHost(path)
			must(t, err)
			defer s.Close()
			share := Share{ID: "stale", Path: filepath.Join(t.TempDir(), "missing"), Grant: crypto.Nonce(), Root: files.FileVersion{VolumeSerial: 1, FileID: "original"}}
			must(t, s.AddShare(share))
			other := share
			other.ID = "other"
			must(t, s.AddShare(other))
			issues, err := RepairShares(dir, nil)
			must(t, err)
			if len(issues) != 2 || issues[1].ShareID != "stale" {
				t.Fatal("missing review")
			}
			want := ErrShareChanged
			switch change {
			case "grant", "root":
				must(t, s.RemoveShare(share.ID))
				if change == "grant" {
					share.Grant = crypto.Nonce()
				} else {
					share.Root.FileID = "replaced"
				}
				must(t, s.AddShare(share))
			case "approval", "other approval":
				id := share.ID
				if change == "other approval" {
					id = other.ID
				}
				_, err = s.db.Exec("UPDATE shares SET approval='' WHERE share_id=?", id)
				must(t, err)
				want = crypto.ErrProtection
				r := files.NewRegistry()
				defer r.Close()
				if err = s.RestoreShares(r); !errors.Is(err, want) {
					t.Fatal("bad signature treated as recoverable", err)
				}
			case "anchor":
				must(t, os.WriteFile(path+".identity", []byte("untrusted"), 0600))
				want = crypto.ErrProtection
			case "lock":
				h, e := lockLedger(filepath.Join(dir, "operations.db"))
				must(t, e)
				defer windows.CloseHandle(h)
				want = windows.ERROR_SHARING_VIOLATION
			}
			if want != ErrShareChanged {
				if report, e := RepairShares(dir, nil); !errors.Is(e, want) || report != nil {
					t.Fatal("inspection bypassed protection", e)
				}
			}
			if _, err = RepairShares(dir, &issues[1]); !errors.Is(err, want) {
				t.Fatal("stale review or invalid store accepted", err)
			}
			var count int
			must(t, s.db.QueryRow("SELECT count(*) FROM shares").Scan(&count))
			if count != 2 {
				t.Fatal("repair mutated store on failure")
			}
		})
	}
}

func TestRepairNeverInitializesHost(t *testing.T) {
	dir := t.TempDir()
	if _, err := RepairShares(dir, nil); err == nil {
		t.Fatal("repair accepted an empty installation")
	}
	entries, err := os.ReadDir(dir)
	must(t, err)
	if len(entries) != 0 {
		t.Fatal("repair wrote into an empty directory")
	}
}
