package agent

import (
	"strings"
	"time"
	"unicode/utf8"

	"pane/daemon/internal/crypto"
)

const (
	maxMessages = 200
	maxText     = 256 << 10
)

// Deltas and final items share an ID. A final item replaces streamed text
// instead of appending a duplicate. Never retain an oversized backing string.
func (s *managed) message(role, text, item string, delta bool) {
	if text == "" {
		return
	}
	s.UpdatedAt = time.Now().UTC()
	var target *Message
	var id string
	if item != "" {
		id = crypto.SHA256([]byte(s.turn + "_" + role + "_" + item))
		for i := len(s.messages) - 1; i >= 0; i-- {
			if s.messages[i].ID == id {
				target = &s.messages[i]
				break
			}
		}
	} else if delta && len(s.messages) > 0 && s.messages[len(s.messages)-1].Role == role {
		target = &s.messages[len(s.messages)-1]
	}
	if target == nil {
		if id == "" {
			id = crypto.Nonce()
		}
		s.messages = append(s.messages, Message{ID: id, Role: role, CreatedAt: s.UpdatedAt})
		target = &s.messages[len(s.messages)-1]
	}
	s.bytes -= len(target.Text)
	if delta {
		text = target.Text + text
	}
	if len(text) > maxText {
		text = text[len(text)-maxText:]
		for !utf8.RuneStart(text[0]) {
			text = text[1:]
		}
		text = strings.Clone(text)
	}
	target.Text = text
	s.bytes += len(text)
	for s.bytes > maxText || len(s.messages) > maxMessages {
		s.bytes -= len(s.messages[0].Text)
		s.messages[0] = Message{}
		s.messages = s.messages[1:]
	}
}
