package signaling

import (
	"errors"
	"maps"
	"strings"
	"unicode"

	"connect/daemon/internal/crypto"
)

var ErrFingerprint = errors.New("missing, unsupported or mismatched DTLS fingerprint")
var ErrCandidate = errors.New("invalid or relay ICE candidate")

type Fingerprint struct {
	Algorithm string `json:"algorithm"`
	Value     string `json:"value"`
}

type pins map[string]bool

func declared(values []Fingerprint) (pins, error) {
	if len(values) == 0 {
		return nil, ErrFingerprint
	}
	result := make(pins)
	for _, v := range values {
		if v.Algorithm != "sha-256" || !crypto.ValidDigest(v.Value) || result[v.Value] {
			return nil, ErrFingerprint
		}
		result[v.Value] = true
	}
	return result, nil
}

func fingerprint(attribute string) (string, error) {
	fields := strings.Fields(attribute)
	if len(fields) != 2 || !strings.EqualFold(fields[0], "sha-256") {
		return "", ErrFingerprint
	}
	octets := strings.Split(fields[1], ":")
	if len(octets) != 32 {
		return "", ErrFingerprint
	}
	for _, octet := range octets {
		if len(octet) != 2 {
			return "", ErrFingerprint
		}
	}
	pin := strings.ToLower(strings.Join(octets, ""))
	if !crypto.ValidDigest(pin) {
		return "", ErrFingerprint
	}
	return pin, nil
}

// This checks fingerprint coverage and the no-relay boundary. The WebRTC
// stack still parses SDP and ICE, and netguard must check the selected path.
func checkSDP(sdp string, want pins) error {
	found := make(pins)
	media, sessionPin, mediaPin := false, false, false
	for _, line := range strings.Split(strings.ReplaceAll(sdp, "\r\n", "\n"), "\n") {
		if line == "" {
			continue
		}
		if len(line) < 2 || line[1] != '=' || strings.ContainsAny(line, "\x00\r\v\f") {
			return ErrFingerprint
		}
		lower := strings.ToLower(line)
		// Do not skip malformed attributes that a more permissive SDP
		// implementation might trim and subsequently recognize.
		if strings.HasPrefix(lower, "a=") && strings.TrimLeftFunc(lower[2:], unicode.IsSpace) != lower[2:] {
			return ErrFingerprint
		}
		switch {
		case strings.HasPrefix(lower, "m="):
			if media && !sessionPin && !mediaPin {
				return ErrFingerprint
			}
			media, mediaPin = true, false
		case strings.HasPrefix(lower, "a=fingerprint"):
			_, attr, ok := strings.Cut(line, ":")
			if !ok || !strings.HasPrefix(lower, "a=fingerprint:") {
				return ErrFingerprint
			}
			fp, err := fingerprint(attr)
			if err != nil {
				return err
			}
			found[fp] = true
			if media {
				mediaPin = true
			} else {
				sessionPin = true
			}
		case strings.HasPrefix(lower, "a=candidate:"):
			if !validCandidate(line[2:]) {
				return ErrCandidate
			}
		}
	}
	if (media && !sessionPin && !mediaPin) || len(found) == 0 || !maps.Equal(found, want) {
		return ErrFingerprint
	}
	return nil
}

func validCandidate(candidate string) bool {
	if strings.ContainsAny(candidate, "\r\n\x00") {
		return false
	}
	fields := strings.Fields(strings.ToLower(candidate))
	if len(fields) < 8 || !strings.HasPrefix(fields[0], "candidate:") || fields[0] == "candidate:" || fields[6] != "typ" {
		return false
	}
	for _, field := range fields[8:] {
		if field == "typ" {
			return false
		}
	}
	switch fields[7] {
	case "host", "srflx", "prflx":
		return true
	}
	return false
}
