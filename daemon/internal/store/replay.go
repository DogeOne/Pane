package store

import (
	"database/sql"
	"errors"
	"time"
)

// Seen reports replays even after volatile negotiation state has been lost.
// RecordNonce remains the definitive, atomic check.
func (s *Store) Seen(sender, nonce string, now time.Time) (bool, error) {
	var seen bool
	err := s.db.QueryRow(`SELECT EXISTS(SELECT 1 FROM signal_replay
        WHERE sender_device_id=? AND nonce=? AND expires_at>?)`, sender, nonce, now.UnixNano()).Scan(&seen)
	return seen, err
}

// RecordNonce commits the nonce only while the other endpoint is still paired.
// Retain through the signed expiry plus the clock tolerance supplied by signaling.
func (s *Store) RecordNonce(peer, sender, nonce string, now, retainUntil time.Time) error {
	tx, err := s.db.Begin()
	if err != nil {
		return err
	}
	defer tx.Rollback()
	if _, err = tx.Exec("DELETE FROM signal_replay WHERE expires_at<=?", now.UnixNano()); err != nil {
		return err
	}
	var ok int
	err = tx.QueryRow("SELECT 1 FROM devices WHERE "+active+"AND device_id=?", peer).Scan(&ok)
	if errors.Is(err, sql.ErrNoRows) {
		return ErrInactive
	}
	if err != nil {
		return err
	}
	res, err := tx.Exec(`INSERT INTO signal_replay VALUES(?,?,?)
        ON CONFLICT(sender_device_id,nonce) DO NOTHING`, sender, nonce, retainUntil.UnixNano())
	if err != nil {
		return err
	}
	n, err := res.RowsAffected()
	if err != nil {
		return err
	}
	if n != 1 {
		return ErrReplay
	}
	return tx.Commit()
}
