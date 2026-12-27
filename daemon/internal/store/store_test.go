package store

import (
	"bytes"
	"crypto/rand"
	"errors"
	"path/filepath"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"connect/daemon/internal/crypto"
	"connect/daemon/internal/store/storetest"
)

func TestBindingsAndStorageIntegrity(t *testing.T) {
	path := filepath.Join(t.TempDir(), "含 空格#test.db")
	s, err := Open(path, "pc")
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	var mode string
	var timeout int
	if err := s.db.QueryRow("PRAGMA journal_mode").Scan(&mode); err != nil || mode != "wal" {
		t.Fatal(mode, err)
	}
	if err := s.db.QueryRow("PRAGMA busy_timeout").Scan(&timeout); err != nil || timeout != 5000 {
		t.Fatal(timeout, err)
	}
	a, b := add(t, s, "a"), add(t, s, "b")
	if err := s.Pair("a", b.SPKI(), secret(), time.Now()); err == nil {
		t.Fatal("overwrote binding")
	}
	if _, err := s.db.Exec(`UPDATE devices SET sealed_secret=(SELECT sealed_secret FROM devices WHERE device_id='a') WHERE device_id='b'`); err != nil {
		t.Fatal(err)
	}
	if _, err := s.PairingKey("b"); err == nil {
		t.Fatal("swapped secret opened")
	}
	if err := s.RevokeDevice("a"); err != nil {
		t.Fatal(err)
	}
	var cleared bool
	if err := s.db.QueryRow("SELECT sealed_secret IS NULL AND approval='' FROM devices WHERE device_id='a'").Scan(&cleared); err != nil || !cleared {
		t.Fatal("revocation left approval material in the row", err)
	}
	if err := s.Pair("c", a.SPKI(), secret(), time.Now()); err == nil {
		t.Fatal("reused revoked pin")
	}
	if _, err := s.PeerBySPKI(a.SPKI()); !errors.Is(err, ErrInactive) {
		t.Fatal(err)
	}
	if _, err := s.PairingKey("a"); !errors.Is(err, ErrInactive) {
		t.Fatal(err)
	}
	if _, err := Open(path, "other"); err == nil {
		t.Fatal("local id silently replaced")
	}
	if _, err := s.db.Exec("UPDATE local_identity SET sealed_private=zeroblob(40)"); err != nil {
		t.Fatal(err)
	}
	if _, err := Open(path, "pc"); err == nil {
		t.Fatal("local identity silently replaced")
	}
}

func TestEveryPeerLookupAuthenticatesSealedBinding(t *testing.T) {
	for _, change := range []string{"replace SPKI and hash", "corrupt seal", "rename device", "machine scope", "missing approval", "invalid approval"} {
		t.Run(change, func(t *testing.T) {
			s, err := Open(filepath.Join(t.TempDir(), "peer.db"), "pc")
			if err != nil {
				t.Fatal(err)
			}
			defer s.Close()
			id := "phone"
			peer := add(t, s, id)
			switch change {
			case "replace SPKI and hash":
				peer, err = crypto.NewIdentity()
				if err != nil {
					t.Fatal(err)
				}
				_, err = s.db.Exec("UPDATE devices SET public_spki=?,fingerprint=?", peer.SPKI(), peer.Fingerprint())
			case "corrupt seal":
				_, err = s.db.Exec("UPDATE devices SET sealed_secret=zeroblob(80)")
			case "rename device":
				id = "other"
				_, err = s.db.Exec("UPDATE devices SET device_id=?", id)
			case "machine scope":
				sealed := storetest.MachineSeal(t, s.purpose(id, peer.Fingerprint()))
				_, err = s.db.Exec("UPDATE devices SET sealed_secret=?", sealed)
			case "missing approval":
				_, err = s.db.Exec("UPDATE devices SET approval=''")
			case "invalid approval":
				_, err = s.db.Exec("UPDATE devices SET approval=?", peer.Sign(nil))
			}
			if err != nil {
				t.Fatal(err)
			}
			if _, err = s.Peer(id); !errors.Is(err, crypto.ErrProtection) {
				t.Errorf("Peer: %v", err)
			}
			if _, err = s.PeerBySPKI(peer.SPKI()); !errors.Is(err, crypto.ErrProtection) {
				t.Errorf("PeerBySPKI: %v", err)
			}
			if _, err = s.PairingKey(id); !errors.Is(err, crypto.ErrProtection) {
				t.Errorf("PairingKey: %v", err)
			}
			if _, err = s.Track(id, func() { t.Error("corrupt peer was tracked") }); !errors.Is(err, crypto.ErrProtection) {
				t.Errorf("Track: %v", err)
			}
			now := time.Now()
			if err = s.RecordNonce(id, id, "n", now, now.Add(time.Minute)); !errors.Is(err, crypto.ErrProtection) {
				t.Errorf("RecordNonce: %v", err)
			}
			if seen, err := s.Seen(id, "n", now); err != nil || seen {
				t.Errorf("tampered row consumed nonce: %v", err)
			}
		})
	}
}

func secret() []byte {
	b := make([]byte, 32)
	rand.Read(b)
	return b
}

func add(t *testing.T, s *Store, id string) *crypto.Identity {
	t.Helper()
	k, err := crypto.NewIdentity()
	if err != nil {
		t.Fatal(err)
	}
	b := secret()
	if err := s.Pair(id, k.SPKI(), b, time.Now()); err != nil {
		t.Fatal(err)
	}
	if got, err := s.PairingKey(id); err != nil || !bytes.Equal(got, b) {
		t.Fatal("secret mismatch", err)
	}
	return k
}

func TestAtomicReplayPruningAndRevocation(t *testing.T) {
	path := filepath.Join(t.TempDir(), "local.db")
	s, err := Open(path, "pc")
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	add(t, s, "a")
	other, err := Open(path, "pc")
	if err != nil {
		t.Fatal(err)
	}
	defer other.Close()
	now := time.Now()
	var wins atomic.Int32
	var wg sync.WaitGroup
	for i := range 16 {
		db := []*Store{s, other}[i%2]
		wg.Go(func() {
			err := db.RecordNonce("a", "a", "n", now, now.Add(time.Minute))
			if err == nil {
				wins.Add(1)
			} else if !errors.Is(err, ErrReplay) {
				t.Error(err)
			}
		})
	}
	wg.Wait()
	if wins.Load() != 1 {
		t.Fatal("nonce committed twice")
	}
	if err := s.RecordNonce("a", "a", "n2", now.Add(time.Minute), now.Add(2*time.Minute)); err != nil {
		t.Fatal(err)
	}
	if seen, err := s.Seen("a", "n", now); err != nil || seen {
		t.Fatal("expired rows were not pruned", err)
	}
	if err := s.RevokeDevice("a"); err != nil {
		t.Fatal(err)
	}
	if err := other.RecordNonce("a", "a", "n3", now, now.Add(time.Minute)); !errors.Is(err, ErrInactive) {
		t.Fatal(err)
	}
	if _, err := s.Track("a", func() {}); !errors.Is(err, ErrInactive) {
		t.Fatal(err)
	}
}

func TestRegistrationRacingRevocation(t *testing.T) {
	s, err := Open(filepath.Join(t.TempDir(), "tracking.db"), "pc")
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	add(t, s, "a")
	add(t, s, "b")
	var stopped, registered atomic.Int32
	var unaffected atomic.Bool
	if _, err = s.Track("b", func() { unaffected.Store(true) }); err != nil {
		t.Fatal(err)
	}
	start := make(chan struct{})
	var wg sync.WaitGroup
	for range 50 {
		wg.Go(func() {
			<-start
			_, err := s.Track("a", func() { stopped.Add(1) })
			if err == nil {
				registered.Add(1)
			} else if !errors.Is(err, ErrInactive) {
				t.Error(err)
			}
		})
	}
	close(start)
	if err := s.RevokeDevice("a"); err != nil {
		t.Fatal(err)
	}
	wg.Wait()
	if registered.Load() != stopped.Load() || unaffected.Load() {
		t.Fatal("lost or misdirected cancellation")
	}
	if err = s.Close(); err != nil || !unaffected.Load() {
		t.Fatal("shutdown did not cancel remaining work", err)
	}
}
