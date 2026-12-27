package pairing

import (
	"encoding/json/v2"
	"os"
	"testing"

	"connect/daemon/internal/crypto"
	"connect/daemon/internal/signaling"
	"connect/daemon/internal/transport/mtls"
)

// Compare the actual serialized field names with the checked-in contracts.
// Behavioral tests separately exercise values, state and message direction.
func TestV1WireFields(t *testing.T) {
	type shape struct {
		Required   []string       `json:"required"`
		Properties map[string]any `json:"properties"`
	}
	read := func(name string) map[string]shape {
		raw, err := os.ReadFile("../../../shared/protocol/" + name + ".schema.json")
		check(t, err)
		var schema struct {
			Defs map[string]shape `json:"$defs"`
		}
		check(t, json.Unmarshal(raw, &schema))
		return schema.Defs
	}
	assert := func(name string, def shape, value any) {
		t.Helper()
		data, err := crypto.Canonical(value)
		check(t, err)
		var fields map[string]any
		check(t, json.Unmarshal(data, &fields))
		for _, key := range def.Required {
			if _, ok := fields[key]; !ok {
				t.Errorf("%s missing %s", name, key)
			}
		}
		for key := range fields {
			if _, ok := def.Properties[key]; !ok {
				t.Errorf("%s unexpected %s", name, key)
			}
		}
	}
	auth := read("auth-pairing-signaling")
	for name, value := range map[string]any{
		"invite":          Invite{LANHints: []string{"test"}},
		"challenge":       Challenge{},
		"response":        Response{},
		"confirmation":    Confirmation{},
		"rotatingChannel": signaling.Channel{},
		"mtlsBinding":     mtls.Binding{},
		"signedSignal":    signaling.SignedSignal{},
		"offer":           signaling.Content{Kind: "offer", SDP: "sdp"},
		"answer":          signaling.Content{Kind: "answer", SDP: "sdp", OfferDigest: "digest", AnswerNonce: "nonce"},
		"candidate":       signaling.Content{Kind: "candidate", Candidate: "candidate", OfferDigest: "digest", AnswerDigest: "digest", AnswerNonce: "nonce", SDPMid: "0", SDPMLineIndex: new(int64)},
	} {
		assert(name, auth[name], value)
	}
	assert("message", read("envelope")["message"], envelope[Challenge]{})
}
