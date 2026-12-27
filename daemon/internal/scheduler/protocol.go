// Package scheduler implements the authenticated, per-peer v1 message queues
// shared by the HTTP/2 and WebRTC transports. Endpoints still check direction,
// authorization, request bindings and semantic limits before executing.
package scheduler

import (
	"bytes"
	"encoding/json/jsontext"
	"encoding/json/v2"
	"errors"
	"regexp"
	"strings"
	"sync"
	"time"

	"github.com/dlclark/regexp2"
	"github.com/santhosh-tekuri/jsonschema/v6"
	"pane/daemon/internal/crypto"
	"pane/shared"
)

const (
	Control    = "control"
	Playback   = "playback"
	Transfer   = "transfer"
	MaxFrame   = 16384
	MaxMessage = 8 << 20
	maxChunks  = 4096
)

var (
	ErrFull     = errors.New("queue capacity reached")
	ErrCanceled = errors.New("request canceled")
	ErrFrame    = errors.New("invalid or oversized frame")
)

type Message struct {
	Version   int            `json:"version"`
	MessageID string         `json:"messageId"`
	RequestID string         `json:"requestId"`
	Lane      string         `json:"lane"`
	Payload   jsontext.Value `json:"payload"`
}

type Frame struct {
	Version       int    `json:"version"`
	MessageID     string `json:"messageId"`
	Lane          string `json:"lane"`
	MaxChunkBytes int    `json:"maxChunkBytes"`
	ChunkIndex    int    `json:"chunkIndex"`
	ChunkCount    int    `json:"chunkCount"`
	Chunk         string `json:"chunkBase64Url"`
}

// Only the Windows filename patterns need negative lookahead.
type filePattern struct{ *regexp2.Regexp }

func (p filePattern) MatchString(s string) bool {
	if len(s) > 32767 {
		return false
	}
	match, err := p.Regexp.MatchString(s)
	return match && err == nil
}

type localOnly struct{}

func (localOnly) Load(string) (any, error) { return nil, crypto.ErrWire }

var messageSchema = sync.OnceValues(func() (*jsonschema.Schema, error) {
	c := jsonschema.NewCompiler()
	c.AssertFormat()
	c.UseLoader(localOnly{})
	c.UseRegexpEngine(func(s string) (jsonschema.Regexp, error) {
		if !strings.Contains(s, "(?!") {
			return regexp.Compile(s)
		}
		pat, err := regexp2.Compile(s, regexp2.ECMAScript)
		if err != nil {
			return nil, err
		}
		pat.MatchTimeout = 50 * time.Millisecond
		return filePattern{pat}, nil
	})
	entries, err := shared.Schemas.ReadDir("protocol")
	if err != nil {
		return nil, err
	}
	const base = "https://pane.invalid/protocol/v1/"
	for _, entry := range entries {
		raw, err := shared.Schemas.ReadFile("protocol/" + entry.Name())
		if err != nil {
			return nil, err
		}
		doc, err := jsonschema.UnmarshalJSON(bytes.NewReader(raw))
		if err != nil {
			return nil, err
		}
		if err = c.AddResource(base+entry.Name(), doc); err != nil {
			return nil, err
		}
	}
	return c.Compile(base + "envelope.schema.json#/$defs/message")
})

func validate(data []byte) error {
	if len(data) > MaxMessage {
		return crypto.ErrWire
	}
	schema, err := messageSchema()
	if err != nil {
		return err
	}
	doc, err := jsonschema.UnmarshalJSON(bytes.NewReader(data))
	if err != nil || schema.Validate(doc) != nil {
		return crypto.ErrWire
	}
	return nil
}

func Encode(m Message) ([]byte, error) {
	if len(m.Payload) > MaxMessage {
		return nil, crypto.ErrWire
	}
	data, err := json.Marshal(m)
	if err != nil {
		return nil, crypto.ErrWire
	}
	if err = validate(data); err != nil {
		return nil, err
	}
	return data, nil
}
func Decode(data []byte) (Message, error) {
	var m Message
	if len(data) > MaxMessage || json.Unmarshal(data, &m, json.RejectUnknownMembers(true)) != nil {
		return Message{}, crypto.ErrWire
	}
	if err := validate(data); err != nil {
		return Message{}, err
	}
	return m, nil
}
func (m Message) cancelTarget() string {
	if m.Lane != Control {
		return ""
	}
	var c struct {
		Kind   string `json:"kind"`
		Target string `json:"targetRequestId"`
	}
	if json.Unmarshal(m.Payload, &c) == nil && c.Kind == "cancel" {
		return c.Target
	}
	return ""
}
