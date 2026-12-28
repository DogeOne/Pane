package agent

import (
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"syscall"
	"time"

	"pane/daemon/internal/crypto"
)

// Read directory metadata only. Rollouts, conversation databases, prompt
// history, CLI configuration and credentials are never opened.
var sessionFile = regexp.MustCompile(`(?i)^([0-9a-f]{8}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{12})$`)

func discover() []AgentSession {
	home, err := os.UserHomeDir()
	if err != nil {
		return nil
	}
	codex := os.Getenv("CODEX_HOME")
	if codex == "" {
		codex = filepath.Join(home, ".codex")
	}
	return recent(codex, filepath.Join(home, ".gemini", "antigravity-cli", "conversations"), time.Now())
}

func recent(codex, agy string, now time.Time) []AgentSession {
	var result []AgentSession
	list := func(provider, dir string, limit int) int {
		if !filepath.IsAbs(dir) || len(filepath.VolumeName(dir)) != 2 {
			return 0
		}
		d, err := os.Open(dir)
		if err != nil {
			return 0
		}
		defer d.Close()
		entries, _ := d.ReadDir(limit)
		for _, entry := range entries {
			if !entry.Type().IsRegular() {
				continue
			}
			name := entry.Name()
			ext := filepath.Ext(name)
			id := strings.TrimSuffix(name, ext)
			if provider == Codex {
				if !strings.HasPrefix(name, "rollout-") || ext != ".jsonl" || len(id) < 36 {
					continue
				}
				id = id[len(id)-36:]
			} else if ext != ".db" && ext != ".pb" {
				continue
			}
			if !sessionFile.MatchString(id) {
				continue
			}
			info, err := entry.Info()
			if err != nil {
				continue
			}
			updated := info.ModTime().UTC()
			created := updated
			if data, ok := info.Sys().(*syscall.Win32FileAttributeData); ok {
				created = time.Unix(0, data.CreationTime.Nanoseconds()).UTC()
			}
			result = append(result, AgentSession{SessionID: "cli_" + crypto.SHA256([]byte(provider+id)), Provider: provider,
				Title:  provider + " · " + updated.Format("2006-01-02 15:04 UTC") + " · " + id[len(id)-6:],
				Source: "cli_discovered", Status: "idle", CreatedAt: created, UpdatedAt: updated})
		}
		return len(entries)
	}
	list(Antigravity, agy, 512)
	remaining := 512
	for day := 0; day < 31 && remaining > 0; day++ {
		date := now.AddDate(0, 0, -day).Format("2006/01/02")
		remaining -= list(Codex, filepath.Join(codex, "sessions", date), remaining)
	}
	newestFirst(result)
	counts := map[string]int{}
	kept := []AgentSession{}
	for _, s := range result {
		if counts[s.Provider] < 20 {
			kept = append(kept, s)
			counts[s.Provider]++
		}
	}
	return kept
}

// Direct reconnects can precede the first overview. Keep directory I/O
// outside the state lock and let refresh coalesce concurrent cache misses.
func (m *Manager) discoverIfUnmanaged(id string) {
	m.mu.Lock()
	managed := m.sessions[id] != nil
	m.mu.Unlock()
	if !managed {
		m.refresh()
	}
}

func (m *Manager) refresh() {
	m.discoveryMu.Lock()
	defer m.discoveryMu.Unlock()
	if time.Now().Before(m.refreshAt) {
		return
	}
	sessions := m.opts.Discover()
	m.mu.Lock()
	defer m.mu.Unlock()
	m.discovered = make(map[string]AgentSession)
	for _, s := range sessions {
		if !providerSlug.MatchString(s.Provider) || !crypto.ValidID(s.SessionID) || strings.HasPrefix(s.SessionID, "orca_") {
			continue
		}
		s.Status = agentState(s.Status)
		s.Source = "cli_discovered"
		s.Writable = false
		s.CanInterrupt, s.CanSendNow, s.Resumable = false, false, false
		m.discovered[s.SessionID] = s
	}
	m.refreshAt = time.Now().Add(time.Minute)
}
