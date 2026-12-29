// Package store owns the daemon's local identity, pair bindings, revocation
// and signaling nonce ledger. Share one Store across all daemon services.
package store

import (
	"bytes"
	"crypto/rand"
	"database/sql"
	"errors"
	"net/url"
	"path/filepath"
	"sync"
	"sync/atomic"
	"time"

	"pane/daemon/internal/crypto"
)

var (
	ErrInactive = errors.New("unknown or revoked device")
	ErrReplay   = errors.New("signaling nonce already used")
)

const schema = `
CREATE TABLE IF NOT EXISTS local_identity (
    singleton INTEGER PRIMARY KEY CHECK (singleton=1),
    device_id TEXT NOT NULL, public_spki BLOB NOT NULL, sealed_private BLOB NOT NULL
) STRICT;
CREATE TABLE IF NOT EXISTS anchor_pending (
    singleton INTEGER PRIMARY KEY CHECK (singleton=1), digest TEXT NOT NULL
) STRICT;
CREATE TABLE IF NOT EXISTS devices (
    device_id TEXT PRIMARY KEY, public_spki BLOB NOT NULL UNIQUE,
    fingerprint TEXT NOT NULL UNIQUE, sealed_secret BLOB, approval TEXT NOT NULL DEFAULT '',
    paired_at INTEGER NOT NULL, revoked_at INTEGER, status TEXT NOT NULL,
    CHECK ((status='active' AND revoked_at IS NULL AND sealed_secret IS NOT NULL) OR
           (status='revoked' AND revoked_at IS NOT NULL AND sealed_secret IS NULL))
) STRICT;
CREATE TABLE IF NOT EXISTS provisional_pairings (
    transcript_digest TEXT PRIMARY KEY, device_id TEXT NOT NULL UNIQUE,
    public_spki BLOB NOT NULL UNIQUE, sealed_secret BLOB NOT NULL, sas TEXT NOT NULL,
    host_confirmed INTEGER NOT NULL CHECK (host_confirmed IN (0,1)),
    committed INTEGER NOT NULL DEFAULT 0 CHECK (committed IN (0,1)),
    created_at TEXT NOT NULL, expires_at TEXT NOT NULL
) STRICT;
CREATE INDEX IF NOT EXISTS provisional_expiry ON provisional_pairings(expires_at);
CREATE TABLE IF NOT EXISTS signal_replay (
    sender_device_id TEXT NOT NULL, nonce TEXT NOT NULL, expires_at INTEGER NOT NULL,
    PRIMARY KEY (sender_device_id, nonce)
) STRICT;
CREATE INDEX IF NOT EXISTS signal_expiry ON signal_replay(expires_at);
CREATE TABLE IF NOT EXISTS wan_settings (
    id INTEGER PRIMARY KEY CHECK (id = 1), enabled INTEGER NOT NULL,
    allow_overlay INTEGER NOT NULL, custom_endpoint TEXT NOT NULL, updated_at TEXT NOT NULL
) STRICT;
CREATE TABLE IF NOT EXISTS wan_signaling (
    id INTEGER PRIMARY KEY CHECK (id = 1), signal_url TEXT NOT NULL, stun_servers TEXT NOT NULL
) STRICT;
CREATE TABLE IF NOT EXISTS shares (
    share_id TEXT PRIMARY KEY, config BLOB NOT NULL, approval TEXT NOT NULL
) STRICT;
CREATE TABLE IF NOT EXISTS trash_tags (
    id TEXT PRIMARY KEY, share_id TEXT NOT NULL, relative_path TEXT NOT NULL,
    name TEXT NOT NULL, is_directory INTEGER NOT NULL, file_version_json TEXT NOT NULL,
    tagged_by_device TEXT NOT NULL, tagged_at INTEGER NOT NULL
) STRICT;
CREATE INDEX IF NOT EXISTS trash_recent ON trash_tags(tagged_at DESC, id);
CREATE TRIGGER IF NOT EXISTS clear_share_trash AFTER DELETE ON shares
BEGIN DELETE FROM trash_tags WHERE share_id=OLD.share_id; END;
CREATE TABLE IF NOT EXISTS playback_progress (
    device_id TEXT NOT NULL, share_id TEXT NOT NULL, relative_path TEXT NOT NULL,
    file_version_json BLOB NOT NULL, position_ms INTEGER NOT NULL, duration_ms INTEGER NOT NULL,
    updated_at INTEGER NOT NULL, PRIMARY KEY(device_id, share_id, relative_path)
) STRICT;
CREATE TRIGGER IF NOT EXISTS clear_device_progress AFTER UPDATE OF status ON devices
WHEN NEW.status='revoked' BEGIN DELETE FROM playback_progress WHERE device_id=NEW.device_id; END;
CREATE TRIGGER IF NOT EXISTS clear_share_progress AFTER DELETE ON shares
BEGIN DELETE FROM playback_progress WHERE share_id=OLD.share_id; END;
`

type Store struct {
	db           *sql.DB
	localID      string
	identity     *crypto.Identity
	peerRevision atomic.Uint64
	trash        trashIndex

	mu   sync.Mutex
	live map[string]map[*subscription]struct{}
}

type subscription struct{ stop func() }

func Open(path, localID string) (*Store, error) {
	if !crypto.ValidID(localID) {
		return nil, crypto.ErrWire
	}
	return open(path, localID)
}

// OpenHost generates an opaque ID only on first use. An existing ID still
// has to match the independently sealed anchor and the host private key.
func OpenHost(path string) (*Store, error) { return open(path, "") }

func open(path, localID string) (*Store, error) {
	if path == "" {
		return nil, crypto.ErrWire
	}
	abs, err := filepath.Abs(path)
	if err != nil {
		return nil, err
	}
	anchor, err := prepareAnchor(abs)
	if err != nil {
		return nil, err
	}
	mode := "rwc"
	if exists, err := anchor.exists(); err != nil {
		return nil, err
	} else if exists {
		// Never create an empty database next to an orphaned final pin.
		mode = "rw"
	}
	s, err := connect(abs, mode)
	if err != nil {
		return nil, err
	}
	s.localID = localID
	if err := s.initialize(anchor, anchorHooks{}); err != nil {
		s.Close()
		return nil, err
	}
	return s, nil
}

func connect(abs, mode string) (*Store, error) {
	file := url.URL{Scheme: "file", Path: "/" + filepath.ToSlash(abs)}
	db, err := sql.Open("sqlite", file.String()+"?mode="+mode+"&_pragma=busy_timeout(5000)&_pragma=synchronous(FULL)&_txlock=immediate")
	if err != nil {
		return nil, err
	}
	db.SetMaxOpenConns(1)
	return &Store{db: db, live: make(map[string]map[*subscription]struct{})}, nil
}

// Per-open fault injection keeps interruption tests independent.
type anchorHooks struct{ beforeCommit, beforePublish func() error }

func (s *Store) initialize(anchor trustAnchor, hooks anchorHooks) error {
	var mode string
	if err := s.db.QueryRow("PRAGMA journal_mode=WAL").Scan(&mode); err != nil {
		return err
	}
	if mode != "wal" {
		return errors.New("WAL unavailable")
	}

	tx, err := s.db.Begin()
	if err != nil {
		return err
	}
	defer tx.Rollback()
	var fresh bool
	if err = tx.QueryRow("SELECT NOT EXISTS(SELECT 1 FROM sqlite_schema)").Scan(&fresh); err != nil {
		return err
	}
	if _, err = tx.Exec(schema); err != nil {
		return err
	}
	if err = migrateTrashPaths(tx); err != nil {
		return err
	}
	if fresh {
		if s.localID == "" {
			s.localID = rand.Text()
		}
		s.identity, err = crypto.NewIdentity()
		if err != nil {
			return err
		}
		sealed, err := s.identity.SealPrivate(s.localID)
		if err != nil {
			return err
		}
		digest, err := anchor.stage(s.localID, s.identity.SPKI())
		if err != nil {
			return err
		}
		if _, err = tx.Exec("INSERT INTO local_identity VALUES(1,?,?,?)", s.localID, s.identity.SPKI(), sealed); err != nil {
			return err
		}
		if _, err = tx.Exec("INSERT INTO anchor_pending VALUES(1,?)", digest); err != nil {
			return err
		}
		if hooks.beforeCommit != nil {
			if err = hooks.beforeCommit(); err != nil {
				return err
			}
		}
		if err = tx.Commit(); err != nil {
			return err
		}
		if hooks.beforePublish != nil {
			if err = hooks.beforePublish(); err != nil {
				return err
			}
		}
		// Re-read the committed row under a new immediate transaction. A
		// concurrent opener may already have completed publication.
		tx, err = s.db.Begin()
		if err != nil {
			return err
		}
		defer tx.Rollback()
	}
	if err = s.verifyHost(tx, anchor, true); err != nil {
		return err
	}
	if err = pruneProvisional(tx, time.Now()); err != nil {
		return err
	}
	return tx.Commit()
}

func (s *Store) verifyHost(tx *sql.Tx, anchor trustAnchor, allowPublish bool) error {
	var id string
	var public, sealed []byte
	err := tx.QueryRow("SELECT device_id, public_spki, sealed_private FROM local_identity WHERE singleton=1").Scan(&id, &public, &sealed)
	if err != nil || !crypto.ValidID(id) || s.localID != "" && id != s.localID ||
		s.identity != nil && !bytes.Equal(s.identity.SPKI(), public) {
		return crypto.ErrIdentity
	}
	var digest string
	// Offline repair may encounter an older database without the staging
	// table. Do not migrate it or finish an interrupted first run here.
	hasPendingTable := allowPublish
	if !allowPublish {
		if err = tx.QueryRow("SELECT EXISTS(SELECT 1 FROM sqlite_schema WHERE name='anchor_pending')").Scan(&hasPendingTable); err != nil {
			return err
		}
	}
	if hasPendingTable {
		err = tx.QueryRow("SELECT digest FROM anchor_pending WHERE singleton=1").Scan(&digest)
		if err != nil && !errors.Is(err, sql.ErrNoRows) {
			return err
		}
		if err == nil && (!allowPublish || !crypto.ValidDigest(digest)) {
			return crypto.ErrProtection
		}
	}
	pending, err := anchor.staged().exists()
	if err != nil {
		return err
	}
	if pending {
		if digest == "" {
			return crypto.ErrProtection
		}
		if _, err = anchor.staged().load(id, public, sealed, digest); err != nil {
			return err
		}
		if err = anchor.publish(); err != nil {
			return err
		}
	}
	// A crash after the rename leaves only the final pin and its pending
	// digest. Never reconstruct either file from SQLite.
	identity, err := anchor.load(id, public, sealed, digest)
	if err != nil {
		return err
	}
	s.localID, s.identity = id, identity
	if digest != "" {
		return changedOne(tx.Exec("DELETE FROM anchor_pending WHERE singleton=1 AND digest=?", digest))
	}
	return nil
}

func (s *Store) Close() error {
	s.mu.Lock()
	defer s.mu.Unlock()
	for id := range s.live {
		s.stopLocked(id)
	}
	err := s.db.Close()
	s.peerRevision.Add(1)
	return err
}

func (s *Store) LocalID() string            { return s.localID }
func (s *Store) Identity() *crypto.Identity { return s.identity }

type Peer struct {
	ID          string
	SPKI        []byte
	Fingerprint string
}

func (s *Store) purpose(id, fingerprint string) string {
	return "pair/" + s.localID + "/" + s.identity.Fingerprint() + "/" + id + "/" + fingerprint
}

// The seal protects confidentiality. Only the anchored host can authorize
// this exact ciphertext and peer, even if DPAPI can decrypt other scopes.
func (s *Store) approvalPayload(id, fingerprint string, sealed []byte) ([]byte, error) {
	data, err := crypto.Canonical(map[string]string{
		"hostDeviceId": s.localID, "hostSPKIHash": s.identity.Fingerprint(),
		"peerDeviceId": id, "peerSPKIHash": fingerprint,
		"sealedPairingSecretHash": crypto.SHA256(sealed),
	})
	if err != nil {
		return nil, err
	}
	return append([]byte("pane/v1/store/approval\x00"), data...), nil
}

// Pair inserts a fresh binding after local approval. Never replace a pin or
// reactivate a tombstone, even if the old key is presented under another ID.
func (s *Store) Pair(id string, spki, secret []byte, now time.Time) error {
	tx, err := s.db.Begin()
	if err != nil {
		return err
	}
	defer tx.Rollback()
	if err = s.insertPair(tx, id, spki, secret, now); err != nil {
		return err
	}
	// A fresh legacy pairing supersedes any interrupted negotiation.
	if _, err = tx.Exec("DELETE FROM provisional_pairings WHERE device_id=? OR public_spki=?", id, spki); err != nil {
		return err
	}
	if err = tx.Commit(); err == nil {
		s.peerRevision.Add(1)
	}
	return err
}

func (s *Store) validatePair(id string, spki, secret []byte) error {
	if !crypto.ValidID(id) || id == s.localID || len(secret) != 32 || bytes.Equal(secret, make([]byte, 32)) {
		return crypto.ErrWire
	}
	if _, err := crypto.ParseIdentity(spki); err != nil {
		return err
	}
	if crypto.SHA256(spki) == s.identity.Fingerprint() {
		return crypto.ErrIdentity
	}
	return nil
}

func (s *Store) insertPair(tx *sql.Tx, id string, spki, secret []byte, now time.Time) error {
	if err := s.validatePair(id, spki, secret); err != nil {
		return err
	}
	fingerprint := crypto.SHA256(spki)
	sealed, err := crypto.Seal(s.purpose(id, fingerprint), secret)
	if err != nil {
		return err
	}
	data, err := s.approvalPayload(id, fingerprint, sealed)
	if err != nil {
		return err
	}
	_, err = tx.Exec(`INSERT INTO devices(device_id,public_spki,fingerprint,sealed_secret,approval,paired_at,status)
        VALUES(?,?,?,?,?,?,'active')`, id, spki, fingerprint, sealed, s.identity.Sign(data), now.UnixNano())
	return err
}

// PeerRevision invalidates discovery indexes owned by this daemon. Always
// authenticate a live binding separately before trusting a cache hit.
func (s *Store) PeerRevision() uint64 { return s.peerRevision.Load() }

const active = " status='active' AND revoked_at IS NULL "
const peerSelect = "SELECT device_id,public_spki,fingerprint,sealed_secret,approval FROM devices WHERE " + active

// Check approval and DPAPI against the same SQLite snapshot. Neither the
// database nor a successful unseal is by itself evidence of local approval.
func (s *Store) readBinding(row *sql.Row) (Peer, []byte, error) {
	var p Peer
	var sealed []byte
	var approval string
	err := row.Scan(&p.ID, &p.SPKI, &p.Fingerprint, &sealed, &approval)
	if errors.Is(err, sql.ErrNoRows) {
		return Peer{}, nil, ErrInactive
	}
	if err != nil {
		return Peer{}, nil, err
	}
	if !crypto.ValidID(p.ID) || crypto.SHA256(p.SPKI) != p.Fingerprint {
		return Peer{}, nil, crypto.ErrIdentity
	}
	if _, err = crypto.ParseIdentity(p.SPKI); err != nil {
		return Peer{}, nil, err
	}
	data, err := s.approvalPayload(p.ID, p.Fingerprint, sealed)
	if err != nil || !crypto.Verify(s.identity.SPKI(), data, approval) {
		return Peer{}, nil, crypto.ErrProtection
	}
	secret, err := crypto.Unseal(s.purpose(p.ID, p.Fingerprint), sealed)
	if err != nil || len(secret) != 32 {
		clear(secret)
		return Peer{}, nil, crypto.ErrProtection
	}
	return p, secret, nil
}

func (s *Store) readPeer(row *sql.Row) (Peer, error) {
	p, secret, err := s.readBinding(row)
	clear(secret)
	return p, err
}

func (s *Store) Peer(id string) (Peer, error) {
	return s.readPeer(s.db.QueryRow(peerSelect+"AND device_id=?", id))
}

func (s *Store) PeerBySPKI(spki []byte) (Peer, error) {
	return s.readPeer(s.db.QueryRow(peerSelect+"AND fingerprint=? AND public_spki=?", crypto.SHA256(spki), spki))
}

// ActiveIDs lists unverified candidates for discovery. PairingKey and Peer
// authenticate each candidate independently, allowing for damaged rows.
func (s *Store) ActiveIDs() ([]string, error) {
	rows, err := s.db.Query("SELECT device_id FROM devices WHERE " + active)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var ids []string
	for rows.Next() {
		var id string
		if err := rows.Scan(&id); err != nil {
			return nil, err
		}
		ids = append(ids, id)
	}
	return ids, rows.Err()
}

// PairingKey returns a transient copy. The caller clears it after derivation.
func (s *Store) PairingKey(id string) ([]byte, error) {
	_, secret, err := s.readBinding(s.db.QueryRow(peerSelect+"AND device_id=?", id))
	return secret, err
}

// Track serializes the last active check and registration with revocation.
// stop must promptly cancel work or close a raw socket without calling Store.
func (s *Store) Track(id string, stop func()) (release func(), err error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if _, err = s.Peer(id); err != nil {
		return nil, err
	}
	sub := &subscription{stop}
	if s.live[id] == nil {
		s.live[id] = make(map[*subscription]struct{})
	}
	s.live[id][sub] = struct{}{}
	return func() {
		s.mu.Lock()
		defer s.mu.Unlock()
		delete(s.live[id], sub)
		if len(s.live[id]) == 0 {
			delete(s.live, id)
		}
	}, nil
}

func (s *Store) RevokeDevice(id string) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	tx, err := s.db.Begin()
	if err != nil {
		return err
	}
	defer tx.Rollback()
	now := time.Now().UnixNano()
	res, err := tx.Exec("UPDATE devices SET status='revoked', revoked_at=?, sealed_secret=NULL, approval='' WHERE "+active+"AND device_id=?", now, id)
	if err != nil {
		return err
	}
	n, err := res.RowsAffected()
	if err != nil {
		return err
	}
	if n == 0 {
		// Revoking an approved phone before its first ack must also pin a
		// tombstone for both the device ID and its certificate key.
		var spki []byte
		err = tx.QueryRow("SELECT public_spki FROM provisional_pairings WHERE device_id=? AND committed=0", id).Scan(&spki)
		if errors.Is(err, sql.ErrNoRows) {
			return ErrInactive
		}
		if err != nil {
			return err
		}
		if _, err = tx.Exec(`INSERT INTO devices(device_id,public_spki,fingerprint,paired_at,revoked_at,status)
			VALUES(?,?,?,?,?,'revoked')`, id, spki, crypto.SHA256(spki), now, now); err != nil {
			return err
		}
	}
	if _, err = tx.Exec(`DELETE FROM provisional_pairings WHERE device_id=?
		OR public_spki=(SELECT public_spki FROM devices WHERE device_id=?)`, id, id); err != nil {
		return err
	}
	if err = tx.Commit(); err != nil {
		return err
	}
	s.peerRevision.Add(1)
	s.stopLocked(id)
	return nil
}

func (s *Store) stopLocked(id string) {
	for sub := range s.live[id] {
		sub.stop()
	}
	delete(s.live, id)
}
