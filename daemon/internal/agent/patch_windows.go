package agent

import (
	"encoding/json"
	"fmt"
	"strings"
	"unicode"
	"unicode/utf8"

	"pane/daemon/internal/crypto"
	"pane/daemon/internal/events"
)

const maxApprovalDetail = 8192

// Codex 0.179 sends FileUpdateChange[] in item/started and
// item/fileChange/patchUpdated. The subsequent approval carries only IDs,
// a reason and possibly a request for a broader session write grant.
type patchKey struct{ turn, item string }
type filePatch struct{ summary, detail, digest string }

func displayPath(path string) bool {
	return path != "" && strings.TrimSpace(path) == path && utf8.ValidString(path) &&
		strings.IndexFunc(path, func(r rune) bool { return !unicode.IsPrint(r) }) < 0
}

func describePatch(raw json.RawMessage) filePatch {
	var changes []struct {
		Path string
		Kind struct {
			Type     string
			MovePath *string `json:"move_path"`
		}
	}
	if !utf8.Valid(raw) || json.Unmarshal(raw, &changes) != nil || len(changes) == 0 {
		return filePatch{}
	}
	var text strings.Builder
	for i, change := range changes {
		if !displayPath(change.Path) {
			return filePatch{}
		}
		var op string
		switch change.Kind.Type {
		case "add":
			op = "create"
		case "update":
			op = "edit"
		case "delete":
			op = "delete"
		default:
			return filePatch{}
		}
		if i > 0 {
			text.WriteByte('\n')
		}
		text.WriteString(op + " " + change.Path)
		if move := change.Kind.MovePath; move != nil {
			if change.Kind.Type != "update" || !displayPath(*move) {
				return filePatch{}
			}
			text.WriteString(" and move to " + *move)
		}
		// A partial list would ask the phone to authorize undisclosed effects.
		if text.Len() > maxApprovalDetail {
			return filePatch{}
		}
	}
	summary := fmt.Sprintf("Review %d file changes", len(changes))
	if len(changes) == 1 {
		summary = "Review file change"
		if text.Len() <= 160 {
			summary = text.String()
		}
	}
	return filePatch{summary, text.String(), crypto.SHA256(raw)}
}

// A change after the phone received a card invalidates that decision,
// including a new diff for the same path and action.
func (s *managed) invalidatePatch(key patchKey) {
	for id, a := range s.manager.pending {
		if a.session == s && a.patch == key {
			s.manager.answer(id, false)
		}
	}
}

func (s *managed) trackPatch(key patchKey, raw json.RawMessage) {
	if key.item == "" || len(key.item) > 512 {
		return
	}
	patch := describePatch(raw)
	if s.patches == nil {
		s.patches = make(map[patchKey]filePatch)
	}
	if old, ok := s.patches[key]; ok && old != patch {
		s.invalidatePatch(key)
	}
	if patch.detail == "" {
		delete(s.patches, key)
		s.message("tool", "File changes unavailable", key.item, false)
		return
	}
	if _, ok := s.patches[key]; ok || len(s.patches) < 32 {
		s.patches[key] = patch
	}
	s.message("tool", patch.detail, key.item, false)
}

func (s *managed) requestPatch(id json.RawMessage, v codexParams, allow, deny object) *events.Event {
	key := patchKey{v.TurnID, v.ItemID}
	if v.Changes != nil {
		s.trackPatch(key, v.Changes)
	}
	patch := s.patches[key]
	detail := patch.detail
	if detail == "" {
		allow = nil
	}
	if v.GrantRoot != "" {
		if !displayPath(v.GrantRoot) {
			allow = nil
		}
		detail += "\nRequested session write access under " + v.GrantRoot
	}
	if v.Reason != "" {
		detail += "\n" + v.Reason
	}
	e := s.ask(id, patch.summary, detail, allow, deny)
	if e != nil {
		s.manager.pending[e.ApprovalRef.ApprovalID].patch = key
	}
	return e
}
