package store

import (
	"bytes"
	"database/sql"
	"errors"
	"strings"
	"time"

	"pane/daemon/internal/crypto"
)

// Keep the fractional part fixed-width so SQLite compares UTC text in time order.
func pairingTime(t time.Time) string {
	return t.UTC().Format("2006-01-02T15:04:05.000000000Z")
}

func pruneProvisional(tx *sql.Tx, now time.Time) error {
	_, err := tx.Exec("DELETE FROM provisional_pairings WHERE expires_at<=?", pairingTime(now))
	return err
}

func (s *Store) pairingTx(now time.Time) (*sql.Tx, error) {
	tx, err := s.db.Begin()
	if err != nil {
		return nil, err
	}
	if err = pruneProvisional(tx, now); err != nil {
		tx.Rollback()
		return nil, err
	}
	return tx, nil
}

// DPAPI alone cannot establish local approval. Bind the host signature inside
// the seal to this exchange and its original deadline, including across restart.
func (s *Store) provisionalPurpose(id string, spki []byte, digest, sas, created, expires string) string {
	return s.purpose(id, crypto.SHA256(spki)) + "/provisional/" + digest + "/" + sas + "/" + created + "/" + expires
}

func provisionalProof(purpose string, secret []byte) []byte {
	return []byte("pane/v1/store/provisional\x00" + purpose + "\x00" + crypto.SHA256(secret))
}

func (s *Store) StageProvisionalPairing(id string, spki, secret []byte, digest, sas string, now, expires time.Time) error {
	if err := s.validatePair(id, spki, secret); err != nil {
		return err
	}
	if !crypto.ValidDigest(digest) || len(sas) != 6 || strings.Trim(sas, "0123456789") != "" || !expires.After(now) {
		return crypto.ErrWire
	}
	created, until := pairingTime(now), pairingTime(expires)
	purpose := s.provisionalPurpose(id, spki, digest, sas, created, until)
	sig := s.identity.Sign(provisionalProof(purpose, secret))
	plain := make([]byte, len(secret)+len(sig))
	defer clear(plain)
	copy(plain, secret)
	copy(plain[len(secret):], sig)
	sealed, err := crypto.Seal(purpose, plain)
	if err != nil {
		return err
	}
	tx, err := s.pairingTx(now)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	// Only a new local approval may supersede an interrupted exchange.
	if _, err = tx.Exec("DELETE FROM provisional_pairings WHERE committed=0 AND (device_id=? OR public_spki=?)", id, spki); err != nil {
		return err
	}
	if err = changedOne(tx.Exec(`INSERT INTO provisional_pairings
		(transcript_digest,device_id,public_spki,sealed_secret,sas,host_confirmed,created_at,expires_at)
		SELECT ?,?,?,?,?,1,?,? WHERE NOT EXISTS (SELECT 1 FROM devices WHERE device_id=? OR public_spki=?)`,
		digest, id, spki, sealed, sas, created, until, id, spki)); err != nil {
		return err
	}
	return tx.Commit()
}

func (s *Store) CancelProvisionalPairing(id string, spki []byte) error {
	_, err := s.db.Exec("DELETE FROM provisional_pairings WHERE device_id=? AND public_spki=? AND committed=0", id, spki)
	return err
}

// ProvisionalPairingDevice resolves a candidate only. Lookup and commit each
// recheck the entire binding and revocation state under an immediate transaction.
func (s *Store) ProvisionalPairingDevice(spki []byte, digest string) (string, error) {
	var id string
	err := s.db.QueryRow("SELECT device_id FROM provisional_pairings WHERE public_spki=? AND transcript_digest=?", spki, digest).Scan(&id)
	return id, err
}

func (s *Store) LookupProvisionalPairing(id string, spki []byte, digest string, now time.Time) (sas string, committed, ok bool, err error) {
	return s.useProvisional(id, spki, digest, now, false)
}

func (s *Store) CommitProvisionalPairing(id string, spki []byte, digest string, now time.Time) error {
	_, _, ok, err := s.useProvisional(id, spki, digest, now, true)
	if err == nil && !ok {
		return ErrInactive
	}
	return err
}

func (s *Store) useProvisional(id string, spki []byte, digest string, now time.Time, promote bool) (string, bool, bool, error) {
	tx, err := s.pairingTx(now)
	if err != nil {
		return "", false, false, err
	}
	defer tx.Rollback()
	var sas, created, expires string
	var sealed []byte
	var committed bool
	err = tx.QueryRow(`SELECT sas, committed, sealed_secret, created_at, expires_at FROM provisional_pairings AS p
		WHERE transcript_digest=? AND device_id=? AND public_spki=? AND host_confirmed=1
		AND NOT EXISTS (SELECT 1 FROM devices WHERE (device_id=p.device_id OR public_spki=p.public_spki)
			AND (p.committed=0 OR status='revoked'))`, digest, id, spki).Scan(&sas, &committed, &sealed, &created, &expires)
	if errors.Is(err, sql.ErrNoRows) {
		return "", false, false, tx.Commit() // retain the expiry pruning on a miss
	}
	if err != nil {
		return "", false, false, err
	}
	purpose := s.provisionalPurpose(id, spki, digest, sas, created, expires)
	plain, err := crypto.Unseal(purpose, sealed)
	defer clear(plain)
	if err != nil || len(plain) <= 32 || !crypto.Verify(s.identity.SPKI(), provisionalProof(purpose, plain[:32]), string(plain[32:])) {
		return "", false, false, crypto.ErrProtection
	}
	if committed {
		// A receipt is never authority to recreate a missing or revoked peer.
		_, key, err := s.readBinding(tx.QueryRow(peerSelect+"AND device_id=? AND public_spki=?", id, spki))
		defer clear(key)
		if errors.Is(err, ErrInactive) {
			return "", false, false, tx.Commit()
		}
		if err != nil || !bytes.Equal(key, plain[:32]) {
			return "", false, false, crypto.ErrProtection
		}
	} else if promote {
		if err = s.insertPair(tx, id, spki, plain[:32], now); err != nil {
			return "", false, false, err
		}
		if err = changedOne(tx.Exec("UPDATE provisional_pairings SET committed=1 WHERE transcript_digest=? AND committed=0", digest)); err != nil {
			return "", false, false, err
		}
	}
	if err = tx.Commit(); err != nil {
		return "", false, false, err
	}
	if promote && !committed {
		s.peerRevision.Add(1)
	}
	return sas, committed || promote, true, nil
}
