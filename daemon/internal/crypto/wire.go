package crypto

import (
	"bytes"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json/jsontext"
	"encoding/json/v2"
	"errors"
	"regexp"
	"time"
)

const MaxSafeInteger = 1<<53 - 1

var (
	ErrWire    = errors.New("invalid v1 encoding")
	idPattern  = regexp.MustCompile(`^[A-Za-z0-9_-]{1,128}$`)
	hexPattern = regexp.MustCompile(`^[0-9a-f]{64}$`)
	utcPattern = regexp.MustCompile(`^\d{4}-\d\d-\d\dT\d\d:\d\d:\d\d(\.\d{1,9})?Z$`)
)

func ValidID(id string) bool    { return idPattern.MatchString(id) }
func ValidDigest(s string) bool { return hexPattern.MatchString(s) }
func ParseUTC(s string) (time.Time, error) {
	if !utcPattern.MatchString(s) {
		return time.Time{}, ErrWire
	}
	return time.Parse(time.RFC3339Nano, s)
}

func Encode(b []byte) string { return base64.RawURLEncoding.EncodeToString(b) }
func Decode(s string) ([]byte, error) {
	b, err := base64.RawURLEncoding.Strict().DecodeString(s)
	if err != nil || s == "" || Encode(b) != s {
		return nil, ErrWire
	}
	return b, nil
}

func Nonce() string {
	var buf [32]byte
	rand.Read(buf[:])
	return Encode(buf[:])
}

func ValidNonce(s string) bool {
	if len(s) < 22 || len(s) > 86 {
		return false
	}
	_, err := Decode(s)
	return err == nil
}

func SHA256(b []byte) string {
	sum := sha256.Sum256(b)
	return hex.EncodeToString(sum[:])
}

// Canonical uses RFC 8785, including UTF-16 property ordering.
func Canonical(v any) ([]byte, error) {
	data, err := json.Marshal(v)
	if err != nil {
		return nil, err
	}
	raw := jsontext.Value(data)
	if err := raw.Canonicalize(); err != nil {
		return nil, err
	}
	return raw, nil
}

func Digest(v any) (string, error) {
	data, err := Canonical(v)
	if err != nil {
		return "", err
	}
	return SHA256(data), nil
}

// DecodeWire rejects duplicate/unknown fields, invalid Unicode and anything
// lost in the typed round trip (nulls, missing fields, empty optional extras).
// Each protocol still checks its own constants, ranges and message direction.
func DecodeWire[T any](data []byte) (T, error) {
	var value, zero T
	if len(data) > 1<<20 || json.Unmarshal(data, &value, json.RejectUnknownMembers(true)) != nil {
		return zero, ErrWire
	}
	raw := jsontext.Value(bytes.Clone(data))
	canonical, err := Canonical(value)
	if err != nil || raw.Canonicalize() != nil || !bytes.Equal(raw, canonical) {
		return zero, ErrWire
	}
	return value, nil
}
