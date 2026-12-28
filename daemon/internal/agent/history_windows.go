package agent

import (
	"database/sql"
	"encoding/json"
	"path/filepath"
	"sync"

	"pane/daemon/internal/crypto"
	"pane/daemon/internal/store"
)

const historyLimit = 64

type history struct {
	db    *sql.DB
	close func()
}

// Store a whole bounded transcript atomically with its local and provider IDs.
// Restarts never inherit a live process, a pending approval, or a turn ID.
type snapshot struct {
	Session        AgentSession
	RemoteThreadID string `json:"remoteThreadId"`
	Messages       []Message
}

func (s *managed) snapshot() snapshot {
	return snapshot{s.AgentSession, s.remote, append([]Message{}, s.messages...)}
}

func (m *Manager) openHistory(path string) *history {
	db, closeDB, err := store.OpenLedgerDB(path)
	if err != nil {
		return nil
	}
	h := &history{db, sync.OnceFunc(func() { m.flushHistory(); _ = closeDB() })}
	if err = m.restore(db); err != nil {
		_ = closeDB()
		return nil
	}
	return h
}

func (m *Manager) restore(db *sql.DB) error {
	if _, err := db.Exec(`CREATE TABLE IF NOT EXISTS sessions (
 session_id TEXT PRIMARY KEY, updated INTEGER NOT NULL, snapshot BLOB NOT NULL
 ) STRICT`); err != nil {
		return err
	}
	rows, err := db.Query("SELECT session_id,snapshot FROM sessions ORDER BY updated DESC LIMIT ?", historyLimit)
	if err != nil {
		return err
	}
	defer rows.Close()
	saved := make(map[string]*managed)
	for rows.Next() {
		var id string
		var raw []byte
		if err = rows.Scan(&id, &raw); err != nil {
			return err
		}
		var v snapshot
		if json.Unmarshal(raw, &v) != nil || !crypto.ValidID(id) || id != v.Session.SessionID || v.Session.Source != "pane_managed" || !filepath.IsAbs(v.Session.CWD) || len(filepath.VolumeName(v.Session.CWD)) != 2 || len(v.Messages) > maxMessages {
			continue
		}
		s := &managed{AgentSession: v.Session, manager: m, remote: v.RemoteThreadID, messages: v.Messages}
		s.Status = "stopped"
		s.Writable, s.CanInterrupt, s.CanSendNow = false, false, false
		s.Resumable = s.Provider == Codex && s.remote != "" && len(s.remote) <= 512
		for _, msg := range s.messages {
			s.bytes += msg.size()
		}
		if s.bytes <= maxText {
			saved[id] = s
		}
	}
	if err = rows.Err(); err != nil {
		return err
	}
	m.sessions = saved
	return nil
}

func (h *history) save(v snapshot) error {
	raw, err := json.Marshal(v)
	if err != nil {
		return err
	}
	tx, err := h.db.Begin()
	if err != nil {
		return err
	}
	defer tx.Rollback()
	// A coalesced flush of a stopped session can race the first send that
	// replaces an empty thread. Never overwrite a newer snapshot.
	if _, err = tx.Exec(`INSERT INTO sessions VALUES(?,?,?)
		ON CONFLICT(session_id) DO UPDATE SET updated=excluded.updated, snapshot=excluded.snapshot
		WHERE excluded.updated >= sessions.updated`, v.Session.SessionID, v.Session.UpdatedAt.UnixNano(), raw); err != nil {
		return err
	}
	if _, err = tx.Exec("DELETE FROM sessions WHERE session_id IN (SELECT session_id FROM sessions ORDER BY updated DESC LIMIT -1 OFFSET ?)", historyLimit); err != nil {
		return err
	}
	return tx.Commit()
}

// Coalesce rapid streaming deltas. The manager lock only protects the copy,
// never SQLite I/O. A failed flush remains dirty for the next tick.
func (m *Manager) flushHistory() {
	if m.history == nil {
		return
	}
	m.mu.Lock()
	var pending []snapshot
	for _, s := range m.sessions {
		if s.dirty {
			pending = append(pending, s.snapshot())
			s.dirty = false
		}
	}
	m.mu.Unlock()
	for _, v := range pending {
		if m.history.save(v) != nil {
			m.mu.Lock()
			if s := m.sessions[v.Session.SessionID]; s != nil {
				s.dirty = true
			}
			m.mu.Unlock()
		}
	}
}

func (m *Manager) Done() <-chan struct{} { return m.ctx.Done() }

// Subscribe before fetching initial detail to avoid dropping an intervening change.
func (m *Manager) Subscribe(id string) (<-chan struct{}, func()) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.watchers[id] == nil {
		m.watchers[id] = make(map[chan struct{}]struct{})
	}
	ch := make(chan struct{}, 1)
	m.watchers[id][ch] = struct{}{}
	return ch, func() {
		m.mu.Lock()
		delete(m.watchers[id], ch)
		if len(m.watchers[id]) == 0 {
			delete(m.watchers, id)
		}
		m.mu.Unlock()
	}
}

func (s *managed) changed() {
	s.dirty = true
	if s.manager == nil {
		return
	}
	for ch := range s.manager.watchers[s.SessionID] {
		select {
		case ch <- struct{}{}:
		default:
		}
	}
}
