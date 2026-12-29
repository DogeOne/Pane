package store

import (
	"bytes"
	"errors"
	"path/filepath"
	"sync"
	"testing"
	"time"

	"pane/daemon/internal/crypto"
)

func provisionalStore(t *testing.T, path string) *Store {
	t.Helper()
	s, err := Open(path, "pc")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { s.Close() })
	return s
}

func TestProvisionalPairingTransactions(t *testing.T) {
	path := filepath.Join(t.TempDir(), "pc.db")
	s := provisionalStore(t, path)
	key, err := crypto.NewIdentity()
	if err != nil {
		t.Fatal(err)
	}
	spki, shared := key.SPKI(), secret()
	digest := crypto.SHA256([]byte("transcript"))
	now := time.Now().Truncate(time.Second)
	expiry := now.Add(10 * time.Minute)
	if err := s.StageProvisionalPairing("phone", spki, shared, digest, "001234", now, expiry); err != nil {
		t.Fatal(err)
	}
	if _, err := s.PeerBySPKI(spki); !errors.Is(err, ErrInactive) {
		t.Fatal("staged key admitted", err)
	}
	if _, err := s.PairingKey("phone"); !errors.Is(err, ErrInactive) {
		t.Fatal("staged secret exposed", err)
	}
	if ids, err := s.ActiveIDs(); err != nil || len(ids) != 0 {
		t.Fatal("uncommitted discovery", ids, err)
	}
	if err := s.Close(); err != nil {
		t.Fatal(err)
	}
	s = provisionalStore(t, path)
	check := func(at time.Time, wantCommitted, wantOK bool) {
		t.Helper()
		sas, committed, ok, err := s.LookupProvisionalPairing("phone", spki, digest, at)
		if err != nil || ok != wantOK || committed != wantCommitted || ok && sas != "001234" || !ok && sas != "" {
			t.Fatal(sas, committed, ok, err)
		}
	}
	check(now, false, true)
	for _, bad := range []struct {
		id, digest string
		spki       []byte
	}{{"other", digest, spki}, {"phone", crypto.SHA256(nil), spki}, {"phone", digest, s.Identity().SPKI()}} {
		if _, _, ok, err := s.LookupProvisionalPairing(bad.id, bad.spki, bad.digest, now); err != nil || ok {
			t.Fatal("lookup accepted a different binding", err)
		}
		if err := s.CommitProvisionalPairing(bad.id, bad.spki, bad.digest, now); !errors.Is(err, ErrInactive) {
			t.Fatal("ack accepted a different binding", err)
		}
	}
	if _, err := s.db.Exec(`CREATE TRIGGER fail_receipt BEFORE UPDATE ON provisional_pairings
		BEGIN SELECT RAISE(ABORT,'simulated interruption'); END`); err != nil {
		t.Fatal(err)
	}
	if err := s.CommitProvisionalPairing("phone", spki, digest, now); err == nil {
		t.Fatal("receipt failure ignored")
	}
	check(now, false, true)
	if _, err := s.Peer("phone"); !errors.Is(err, ErrInactive) || s.PeerRevision() != 0 {
		t.Fatal("partial promotion", err)
	}
	if _, err := s.db.Exec("DROP TRIGGER fail_receipt"); err != nil {
		t.Fatal(err)
	}
	other := provisionalStore(t, path)
	var wg sync.WaitGroup
	for i := range 8 {
		db := []*Store{s, other}[i%2]
		wg.Go(func() {
			if err := db.CommitProvisionalPairing("phone", spki, digest, now); err != nil {
				t.Error(err)
			}
		})
	}
	wg.Wait()
	if s.PeerRevision()+other.PeerRevision() != 1 {
		t.Fatal("duplicate promotion")
	}
	if err := s.StageProvisionalPairing("phone", spki, secret(), crypto.SHA256(nil), "123456", now, expiry); err == nil {
		t.Fatal("active device staged again")
	}
	check(expiry.Add(-time.Nanosecond), true, true)
	check(expiry, false, false)
	if err := s.CommitProvisionalPairing("phone", spki, digest, expiry); !errors.Is(err, ErrInactive) {
		t.Fatal("expired ack", err)
	}
	var rows int
	if err := s.db.QueryRow("SELECT COUNT(*) FROM provisional_pairings").Scan(&rows); err != nil || rows != 0 {
		t.Fatal("expired receipt not pruned", rows, err)
	}
	if got, err := s.PairingKey("phone"); err != nil || !bytes.Equal(got, shared) {
		t.Fatal("pairing changed on retry or receipt expiry", err)
	}
}

func TestProvisionalRevocation(t *testing.T) {
	for _, phase := range []string{"before ack", "after ack"} {
		t.Run(phase, func(t *testing.T) {
			s := provisionalStore(t, filepath.Join(t.TempDir(), "pc.db"))
			key, err := crypto.NewIdentity()
			if err != nil {
				t.Fatal(err)
			}
			other, err := crypto.NewIdentity()
			if err != nil {
				t.Fatal(err)
			}
			now := time.Now()
			digest := crypto.SHA256(key.SPKI())
			stage := func(id string, k *crypto.Identity) error {
				return s.StageProvisionalPairing(id, k.SPKI(), secret(), digest, "123456", now, now.Add(10*time.Minute))
			}
			if err := stage("phone", key); err != nil {
				t.Fatal(err)
			}
			if phase == "after ack" {
				if err := s.CommitProvisionalPairing("phone", key.SPKI(), digest, now); err != nil {
					t.Fatal(err)
				}
			}
			// Retain a test copy to simulate a stale receipt reappearing on disk.
			if _, err := s.db.Exec("CREATE TEMP TABLE stale AS SELECT * FROM provisional_pairings"); err != nil {
				t.Fatal(err)
			}
			if err := s.RevokeDevice("phone"); err != nil {
				t.Fatal(err)
			}
			if _, err := s.ProvisionalPairingDevice(key.SPKI(), digest); err == nil {
				t.Fatal("provisional data survived revoke")
			}
			if stage("phone", other) == nil || stage("other", key) == nil || s.Pair("other", key.SPKI(), secret(), now) == nil {
				t.Fatal("reused revoked ID or key")
			}
			if _, err := s.db.Exec("INSERT INTO provisional_pairings SELECT * FROM stale"); err != nil {
				t.Fatal(err)
			}
			if _, _, ok, err := s.LookupProvisionalPairing("phone", key.SPKI(), digest, now); ok || err != nil {
				t.Fatal("revoked receipt recovered", err)
			}
			if s.CommitProvisionalPairing("phone", key.SPKI(), digest, now) == nil {
				t.Fatal("revoked receipt committed")
			}
			if _, err := s.PeerBySPKI(key.SPKI()); !errors.Is(err, ErrInactive) {
				t.Fatal("revoked key resurrected", err)
			}
		})
	}
}

func TestProvisionalApprovalIntegrity(t *testing.T) {
	s := provisionalStore(t, filepath.Join(t.TempDir(), "pc.db"))
	key, err := crypto.NewIdentity()
	if err != nil {
		t.Fatal(err)
	}
	now := time.Now()
	digest := crypto.SHA256(key.SPKI())
	for _, edit := range []string{"sas='999999'", "expires_at='2099-01-01T00:00:00.000000000Z'", "sealed_secret=zeroblob(80)", "host_confirmed=0"} {
		if err := s.StageProvisionalPairing("phone", key.SPKI(), secret(), digest, "000000", now, now.Add(10*time.Minute)); err != nil {
			t.Fatal(err)
		}
		if _, err := s.db.Exec("UPDATE provisional_pairings SET " + edit); err != nil {
			t.Fatal(err)
		}
		if _, _, ok, _ := s.LookupProvisionalPairing("phone", key.SPKI(), digest, now); ok {
			t.Fatal("tampered recovery", edit)
		}
		if err := s.CommitProvisionalPairing("phone", key.SPKI(), digest, now); err == nil {
			t.Fatal("tampered promotion", edit)
		}
	}
}
