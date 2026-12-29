package store

import (
	"bytes"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"golang.org/x/sys/windows"
	"pane/daemon/internal/crypto"
)

func must(t *testing.T, err error) {
	t.Helper()
	if err != nil {
		t.Fatal(err)
	}
}

func interruptAnchor(t *testing.T, beforeCommit bool) (string, trustAnchor, string, string) {
	t.Helper()
	path := filepath.Join(t.TempDir(), "host.db")
	a, err := prepareAnchor(path)
	must(t, err)
	s, err := connect(path, "rwc")
	must(t, err)
	stop := errors.New("simulated interruption")
	fault := func() error {
		// file checks the owner, protected DACL, link count and file type.
		f, err := a.staged().file(false)
		must(t, err)
		must(t, f.Close())
		if _, err = os.Lstat(a.path); !errors.Is(err, os.ErrNotExist) {
			t.Fatal("anchor published before verification", err)
		}
		return stop
	}
	hooks := anchorHooks{beforePublish: fault}
	if beforeCommit {
		hooks = anchorHooks{beforeCommit: fault}
	}
	if err = s.initialize(a, hooks); !errors.Is(err, stop) {
		t.Fatal("fault did not interrupt first run", err)
	}
	must(t, s.Close())
	return path, a, s.LocalID(), s.Identity().Fingerprint()
}

func TestFirstRunAnchorInterruption(t *testing.T) {
	for _, stage := range []string{"before commit", "before publish", "after publish"} {
		t.Run(stage, func(t *testing.T) {
			path, a, id, fingerprint := interruptAnchor(t, stage == "before commit")
			switch stage {
			case "before commit":
				// A crash can also leave a partial ciphertext.
				must(t, os.WriteFile(a.staged().path, []byte("partial"), 0600))
			case "after publish":
				must(t, a.publish())
			}
			s, err := OpenHost(path)
			must(t, err)
			if stage != "before commit" && (s.LocalID() != id || s.Identity().Fingerprint() != fingerprint) {
				t.Fatal("committed identity was replaced")
			}
			if _, err = os.Lstat(a.staged().path); !errors.Is(err, os.ErrNotExist) {
				t.Fatal("stale stage", err)
			}
			var count int
			must(t, s.db.QueryRow("SELECT count(*) FROM anchor_pending").Scan(&count))
			if count != 0 {
				t.Fatal("live store still permits first-run recovery")
			}
			must(t, s.Close())
			next, err := OpenHost(path)
			must(t, err)
			must(t, next.Close())
			if next.Identity().Fingerprint() != s.Identity().Fingerprint() {
				t.Fatal("pin changed on restart")
			}
		})
	}
}

func TestAnchorRefusesAmbiguousOrTamperedFirstRun(t *testing.T) {
	for _, change := range []string{"orphan", "final collision", "staged bytes", "committed ID", "committed SPKI", "lost row", "renamed final"} {
		t.Run(change, func(t *testing.T) {
			path, a, _, _ := interruptAnchor(t, change == "orphan")
			switch change {
			case "orphan":
				must(t, a.publish())
			case "final collision":
				// Even a valid existing pin for this key must not be replaced.
				data, err := os.ReadFile(a.staged().path)
				must(t, err)
				f, err := a.file(true)
				must(t, err)
				_, err = f.Write(data)
				must(t, err)
				must(t, f.Close())
			case "staged bytes":
				must(t, os.WriteFile(a.staged().path, []byte("bad"), 0600))
			case "committed ID", "committed SPKI":
				s, err := connect(path, "rw")
				must(t, err)
				stmt := "UPDATE local_identity SET device_id='different'"
				if change == "committed SPKI" {
					stmt = "UPDATE local_identity SET public_spki=zeroblob(44)"
				}
				_, err = s.db.Exec(stmt)
				must(t, err)
				must(t, s.Close())
			case "lost row", "renamed final":
				s, err := OpenHost(path)
				must(t, err)
				if change == "lost row" {
					_, err = s.db.Exec("DELETE FROM local_identity")
					must(t, err)
				}
				must(t, s.Close())
				must(t, os.Rename(a.path, a.staged().path))
			}
			before, statErr := os.Stat(a.path)
			if s, err := OpenHost(path); err == nil {
				s.Close()
				t.Fatal("adopted unverified material")
			}
			after, err := os.Stat(a.path)
			if statErr == nil && (err != nil || !os.SameFile(before, after)) ||
				errors.Is(statErr, os.ErrNotExist) && !errors.Is(err, os.ErrNotExist) {
				t.Fatal("replaced or published a final pin")
			}
		})
	}
}

func TestOrphanPinNeverRecreatesDatabase(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "host.db")
	s, err := OpenHost(path)
	must(t, err)
	must(t, s.Close())
	must(t, os.Rename(path, path+".moved"))
	if host, err := OpenHost(path); err == nil {
		host.Close()
		t.Fatal("reinitialized under an orphan pin")
	}
	if _, err = RepairShares(dir, nil); err == nil {
		t.Fatal("offline repair opened an orphan pin")
	}
	if _, err = os.Lstat(path); !errors.Is(err, os.ErrNotExist) {
		t.Fatal("created a database next to an orphan pin", err)
	}
}

func TestAnchorAndStoreRestrictedToCurrentUser(t *testing.T) {
	token, err := windows.GetCurrentProcessToken().GetTokenUser()
	must(t, err)
	for _, create := range []bool{false, true} {
		dir := t.TempDir()
		if create {
			dir = filepath.Join(dir, "store")
		}
		path := filepath.Join(dir, "pc.db")
		s, err := Open(path, "pc")
		must(t, err)
		original := s.Identity().Fingerprint()
		add(t, s, "phone")
		must(t, s.Close())
		sealed, err := os.ReadFile(path + ".identity")
		must(t, err)
		trusted, err := crypto.Unseal("anchor/pc", sealed)
		must(t, err)
		if crypto.SHA256(trusted) != original || bytes.Contains(sealed, trusted) {
			t.Fatal("anchor does not protect the original host SPKI")
		}
		for name, flags := range map[string]string{dir: "OICI", path + ".identity": ""} {
			sd, err := windows.GetNamedSecurityInfo(name, windows.SE_FILE_OBJECT, windows.OWNER_SECURITY_INFORMATION|windows.DACL_SECURITY_INFORMATION)
			must(t, err)
			owner, _, err := sd.Owner()
			must(t, err)
			control, _, err := sd.Control()
			must(t, err)
			acl, _, err := sd.DACL()
			must(t, err)
			want := "(A;" + flags + ";FA;;;" + token.User.Sid.String() + ")"
			if !owner.Equals(token.User.Sid) || control&windows.SE_DACL_PROTECTED == 0 || acl == nil || acl.AceCount != 1 || !strings.Contains(sd.String(), want) {
				t.Fatalf("unexpected private ACL on %s: %s", name, sd.String())
			}
		}
		s, err = Open(path, "pc")
		must(t, err)
		if s.Identity().Fingerprint() != original {
			t.Fatal("lost host pin")
		}
		_, err = s.Peer("phone")
		must(t, err)
		must(t, s.Close())
	}
}

func TestStoreDoesNotTakeOverSharedDirectory(t *testing.T) {
	dir := t.TempDir()
	must(t, os.WriteFile(filepath.Join(dir, "unrelated"), []byte("existing"), 0600))
	if s, err := Open(filepath.Join(dir, "pc.db"), "pc"); err == nil {
		s.Close()
		t.Fatal("changed ACLs of an unrelated folder")
	}
}

func TestMissingOrUnprotectedAnchorFailsClosed(t *testing.T) {
	for _, change := range []string{"missing", "corrupt", "unprotected file", "unprotected directory", "hard link"} {
		t.Run(change, func(t *testing.T) {
			path := filepath.Join(t.TempDir(), "pc.db")
			s, err := Open(path, "pc")
			must(t, err)
			add(t, s, "phone")
			must(t, s.Close())
			name := path + ".identity"
			switch change {
			case "missing":
				must(t, os.Rename(name, name+".hidden"))
			case "corrupt":
				must(t, os.WriteFile(name, []byte("not a sealed identity"), 0600))
			case "hard link":
				must(t, os.Link(name, name+".link"))
			default:
				if change == "unprotected directory" {
					name = filepath.Dir(path)
				}
				sd, err := windows.GetNamedSecurityInfo(name, windows.SE_FILE_OBJECT, windows.DACL_SECURITY_INFORMATION)
				must(t, err)
				acl, _, err := sd.DACL()
				must(t, err)
				must(t, windows.SetNamedSecurityInfo(name, windows.SE_FILE_OBJECT,
					windows.DACL_SECURITY_INFORMATION|windows.UNPROTECTED_DACL_SECURITY_INFORMATION, nil, nil, acl, nil))
			}
			if reopened, err := Open(path, "pc"); err == nil {
				reopened.Close()
				t.Fatal("adopted SQLite as a new trust anchor")
			}
		})
	}
}

func TestSwappingHostAndPeerRowsCannotReplaceAnchor(t *testing.T) {
	path := filepath.Join(t.TempDir(), "pc.db")
	s, err := Open(path, "pc")
	must(t, err)
	defer s.Close()
	original := s.Identity().Fingerprint()
	replacement, err := crypto.NewIdentity()
	must(t, err)
	sealed, err := replacement.SealPrivate("pc")
	must(t, err)
	_, err = crypto.OpenIdentity("pc", replacement.SPKI(), sealed)
	must(t, err)
	_, err = s.db.Exec("UPDATE local_identity SET public_spki=?,sealed_private=?", replacement.SPKI(), sealed)
	must(t, err)
	// Both the proof and DPAPI purpose are internally consistent under
	// the replacement key. That key is not this daemon's trust anchor.
	other := &Store{db: s.db, localID: "pc", identity: replacement}
	add(t, other, "unapproved")
	if _, err = s.Peer("unapproved"); !errors.Is(err, crypto.ErrProtection) || s.Identity().Fingerprint() != original {
		t.Fatal("live store adopted replacement authority", err)
	}
	must(t, s.Close())
	if reopened, err := Open(path, "pc"); err == nil {
		reopened.Close()
		t.Fatal("reopen adopted replacement authority")
	}
}

func TestApprovalBindsCiphertextAndRequiresDPAPI(t *testing.T) {
	s, err := Open(filepath.Join(t.TempDir(), "approval.db"), "pc")
	must(t, err)
	defer s.Close()
	peer := add(t, s, "phone")
	var sealed []byte
	var proof string
	must(t, s.db.QueryRow("SELECT sealed_secret,approval FROM devices").Scan(&sealed, &proof))
	data, err := crypto.Canonical(map[string]string{
		"hostDeviceId": "pc", "hostSPKIHash": s.Identity().Fingerprint(),
		"peerDeviceId": "phone", "peerSPKIHash": peer.Fingerprint(),
		"sealedPairingSecretHash": crypto.SHA256(sealed),
	})
	must(t, err)
	message := append([]byte("pane/v1/store/approval\x00"), data...)
	if !crypto.Verify(s.Identity().SPKI(), message, proof) || crypto.Verify(s.Identity().SPKI(), data, proof) {
		t.Fatal("wrong approval fields or signing domain")
	}
	// Re-sealing the same secret under the correct purpose must not preserve the old approval.
	key, err := s.PairingKey("phone")
	must(t, err)
	defer clear(key)
	next, err := crypto.Seal(s.purpose("phone", peer.Fingerprint()), key)
	must(t, err)
	if bytes.Equal(next, sealed) {
		t.Fatal("expected a fresh seal")
	}
	_, err = s.db.Exec("UPDATE devices SET sealed_secret=?", next)
	must(t, err)
	if _, err = s.Peer("phone"); !errors.Is(err, crypto.ErrProtection) {
		t.Fatal("old proof accepted", err)
	}
	// Conversely, a valid signature cannot replace a successful purpose-bound unseal.
	wrong, err := crypto.Seal("different purpose", key)
	must(t, err)
	data, err = s.approvalPayload("phone", peer.Fingerprint(), wrong)
	must(t, err)
	_, err = s.db.Exec("UPDATE devices SET sealed_secret=?,approval=?", wrong, s.Identity().Sign(data))
	must(t, err)
	if _, err = s.Peer("phone"); !errors.Is(err, crypto.ErrProtection) {
		t.Fatal("bad DPAPI binding accepted", err)
	}
	if err = s.RecordNonce("phone", "phone", "test", time.Now(), time.Now().Add(time.Minute)); !errors.Is(err, crypto.ErrProtection) {
		t.Fatal("nonce accepted for a bad binding", err)
	}
}
