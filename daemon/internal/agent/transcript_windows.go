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
	s.block(Message{Role: role, Text: text}, item, delta)
}

func first(values ...string) string {
	for _, x := range values {
		if x != "" {
			return x
		}
	}
	return ""
}

func preview(text string) string {
	text = strings.TrimSpace(text)
	n := 0
	for i := range text {
		if n == 240 {
			text = text[:i]
			break
		}
		n++
	}
	return strings.Join(strings.Fields(text), " ")
}

func (m Message) size() int { return len(m.Text) + len(m.Title) + len(m.Diff) }

func tail(text string, limit int) string {
	if len(text) <= limit {
		return text
	}
	text = text[len(text)-limit:]
	for len(text) > 0 && !utf8.RuneStart(text[0]) {
		text = text[1:]
	}
	return strings.Clone(text)
}

func (s *managed) block(b Message, item string, delta bool) {
	role := b.Role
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
	s.bytes -= target.size()
	b.ID, b.CreatedAt = target.ID, target.CreatedAt
	b.Kind = first(b.Kind, target.Kind)
	if b.Kind == "" {
		switch role {
		case "tool", "system", "thinking":
			b.Kind = role
		default:
			b.Kind = "text"
		}
	}
	if role == "thinking" {
		b.Title = "Thinking"
	}
	b.Title = tail(first(b.Title, target.Title), 8192)
	b.Status = first(b.Status, target.Status)
	b.Diff = tail(first(b.Diff, target.Diff), maxText-len(b.Title))
	if delta {
		b.Text = target.Text + b.Text
	} else if b.Text == "" && b.Kind == "tool" {
		b.Text = target.Text
	}
	b.Text = tail(b.Text, maxText-len(b.Title)-len(b.Diff))
	*target = b
	s.bytes += b.size()
	s.LastPreview = preview(first(b.Text, b.Title, b.Diff))
	for s.bytes > maxText || len(s.messages) > maxMessages {
		s.bytes -= s.messages[0].size()
		s.messages[0] = Message{}
		s.messages = s.messages[1:]
	}
	s.changed()
}

func toolStatus(state string) string {
	switch state {
	case "completed", "success", "done", "succeeded":
		return "completed"
	case "failed", "error", "declined", "cancelled", "canceled":
		return "failed"
	default:
		return "running"
	}
}
