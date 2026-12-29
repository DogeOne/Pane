package server

import (
	"bytes"
	"errors"
	"net"
	"os"
	"path/filepath"
	"testing"
	"time"

	"golang.org/x/sys/windows"
	"pane/daemon/internal/admin"
	"pane/daemon/internal/crypto"
	"pane/daemon/internal/files"
	"pane/daemon/internal/store"
)

func blockedStartup(t *testing.T, dir string) []store.UnavailableShare {
	t.Helper()
	listeners := 0
	host, err := Start(Config{DataDir: dir, MTLSAddr: "127.0.0.1:0", PairAddr: "127.0.0.1:0", AdminAddr: "127.0.0.1:0", DisableMDNS: true,
		wrapListener: func(l net.Listener) net.Listener { listeners++; return l }})
	if host != nil {
		host.Close()
		t.Fatal("host started with an unavailable share")
	}
	var blocked *ShareStartupError
	if !errors.As(err, &blocked) || listeners != 0 {
		t.Fatal("expected failure before listeners", err, listeners)
	}
	if _, err = os.Stat(filepath.Join(dir, "admin.json")); !errors.Is(err, os.ErrNotExist) {
		t.Fatal("admin endpoint published", err)
	}
	return blocked.Unavailable
}

func TestStartupRequiresOriginalShareRoots(t *testing.T) {
	dir, root := t.TempDir(), t.TempDir()
	s, a := launch(t, dir)
	for _, name := range []string{"one", "two", "three"} {
		path := filepath.Join(root, name)
		must(t, os.Mkdir(path, 0700))
		must(t, a.Call(t.Context(), "share/add", admin.Share{ID: name, Path: path, Permissions: files.Permissions{Browse: true}}, nil))
	}
	original, err := s.db.Shares()
	must(t, err)
	must(t, s.Close())
	for _, share := range original {
		must(t, os.Rename(share.Path, share.Path+".disconnected"))
	}
	must(t, os.Mkdir(filepath.Join(root, "two"), 0700))
	must(t, os.WriteFile(filepath.Join(root, "three"), []byte("file"), 0600))
	failed := blockedStartup(t, dir)
	reasons := map[string]string{"one": "missing", "two": "replaced", "three": "invalid_root"}
	if len(failed) != len(original) {
		t.Fatal("missing startup diagnostics", len(failed))
	}
	for i, issue := range failed {
		if issue.ShareID != original[i].ID || issue.Path != original[i].Path || issue.Reason != reasons[issue.ShareID] || issue.ParentShareID != "" {
			t.Fatal("incorrect startup diagnostic", issue.ShareID, issue.Path, issue.Reason)
		}
	}
	report, err := store.RepairShares(dir, nil)
	must(t, err)
	if len(report) != len(failed) || report[0] != failed[0] || report[2] != failed[2] {
		t.Fatal("offline diagnostics differ")
	}
	for _, share := range original {
		if share.ID != "one" {
			must(t, os.Rename(share.Path, share.Path+".replacement"))
		}
		must(t, os.Rename(share.Path+".disconnected", share.Path))
	}
	if _, err = store.RepairShares(dir, &failed[0]); !errors.Is(err, store.ErrShareChanged) {
		t.Fatal("forgot a reconnected root", err)
	}
	s, _ = launch(t, dir)
	for _, share := range original {
		got, err := s.db.GetShare(share.ID)
		must(t, err)
		if got != share {
			t.Fatal("changed original grant")
		}
	}
}

func TestRepairRestrictiveChildKeepsOtherGrantsAndPairing(t *testing.T) {
	dir, parent := t.TempDir(), t.TempDir()
	child := filepath.Join(parent, "Private")
	must(t, os.Mkdir(child, 0700))
	s, a := launch(t, dir)
	key, err := crypto.NewIdentity()
	must(t, err)
	secret := bytes.Repeat([]byte{42}, 32)
	must(t, s.db.Pair("phone", key.SPKI(), secret, time.Now()))
	id, pin := s.db.LocalID(), s.db.Identity().Fingerprint()
	for _, share := range []admin.Share{
		{ID: "child", Path: child},
		{ID: "parent", Path: parent, Permissions: files.Permissions{Browse: true, Download: true, Stat: true}},
		{ID: "other", Path: t.TempDir(), Permissions: files.Permissions{Stat: true}},
	} {
		must(t, a.Call(t.Context(), "share/add", share, nil))
	}
	if _, err = s.registry.Stat("phone", files.Path("parent", "Private")); !errors.Is(err, files.AccessDenied) {
		t.Fatal("child was not restrictive", err)
	}
	original, err := s.db.Shares()
	must(t, err)
	if _, err = store.RepairShares(dir, nil); !errors.Is(err, windows.ERROR_SHARING_VIOLATION) {
		t.Fatal("offline repair raced the daemon", err)
	}
	must(t, s.Close())
	must(t, os.Rename(child, child+".unplugged"))
	failed := blockedStartup(t, dir)
	if len(failed) != 1 || failed[0].ShareID != "child" || failed[0].ParentShareID != "parent" || failed[0].ParentPath != parent || failed[0].ParentShareWarning == "" {
		t.Fatal("missing parent warning")
	}
	wrong := failed[0]
	wrong.ShareID = "other"
	if _, err = store.RepairShares(dir, &wrong); !errors.Is(err, store.ErrShareChanged) {
		t.Fatal("wrong share forgotten", err)
	}
	left, err := store.RepairShares(dir, &failed[0])
	must(t, err)
	if len(left) != 0 {
		t.Fatal("child remains")
	}
	if _, err = os.Stat(filepath.Join(dir, "admin.json")); !errors.Is(err, os.ErrNotExist) {
		t.Fatal("repair started admin listener", err)
	}
	s, _ = launch(t, dir)
	if id != s.db.LocalID() || pin != s.db.Identity().Fingerprint() {
		t.Fatal("host identity changed")
	}
	got, err := s.db.PairingKey("phone")
	must(t, err)
	if !bytes.Equal(got, secret) {
		t.Fatal("pairing key changed")
	}
	current, err := s.db.Shares()
	must(t, err)
	if len(current) != 2 || current[0] != original[1] || current[1] != original[2] {
		t.Fatal("unexpected changes to other shares")
	}
}
