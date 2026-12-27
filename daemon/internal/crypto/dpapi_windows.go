package crypto

import (
	"bytes"
	"crypto/hmac"
	"crypto/rand"
	"crypto/sha256"
	"errors"
	"unsafe"

	"golang.org/x/sys/windows"
)

var ErrProtection = errors.New("DPAPI key protection failed")

// Seal wraps small secrets for this Windows user. The random integrity key is
// inside DPAPI. Authenticate the entire opaque result as well: Windows does
// not promise to reject every malformed blob (including trailing data).
func Seal(purpose string, plaintext []byte) ([]byte, error) {
	if purpose == "" || len(plaintext) == 0 || len(plaintext) > 4096 {
		return nil, ErrProtection
	}
	payload := make([]byte, sha256.Size+len(plaintext))
	defer clear(payload)
	key := payload[:sha256.Size]
	rand.Read(key)
	copy(payload[sha256.Size:], plaintext)
	blob, err := dpapi(true, purpose, payload)
	if err != nil {
		return nil, err
	}
	return append(blob, tag(key, purpose, blob)...), nil
}

func Unseal(purpose string, sealed []byte) ([]byte, error) {
	if purpose == "" || len(sealed) <= sha256.Size || len(sealed) > 64<<10 {
		return nil, ErrProtection
	}
	blob, mac := sealed[:len(sealed)-sha256.Size], sealed[len(sealed)-sha256.Size:]
	payload, err := dpapi(false, purpose, blob)
	if err != nil {
		return nil, err
	}
	defer clear(payload)
	if len(payload) <= sha256.Size || !hmac.Equal(mac, tag(payload[:sha256.Size], purpose, blob)) {
		return nil, ErrProtection
	}
	return bytes.Clone(payload[sha256.Size:]), nil
}

func tag(key []byte, purpose string, blob []byte) []byte {
	h := hmac.New(sha256.New, key)
	h.Write([]byte(purpose))
	h.Write([]byte{0})
	h.Write(blob)
	return h.Sum(nil)
}

func dpapi(protect bool, purpose string, data []byte) ([]byte, error) {
	entropy := sha256.Sum256([]byte("connect/v1/dpapi\x00" + purpose))
	in := windows.DataBlob{Size: uint32(len(data)), Data: &data[0]}
	extra := windows.DataBlob{Size: uint32(len(entropy)), Data: &entropy[0]}
	var out windows.DataBlob
	var err error
	const flags = windows.CRYPTPROTECT_UI_FORBIDDEN
	if protect {
		err = windows.CryptProtectData(&in, nil, &extra, 0, nil, flags, &out)
	} else {
		err = windows.CryptUnprotectData(&in, nil, &extra, 0, nil, flags, &out)
	}
	if err != nil || out.Data == nil {
		return nil, ErrProtection
	}
	defer windows.LocalFree(windows.Handle(unsafe.Pointer(out.Data)))
	buffer := unsafe.Slice(out.Data, out.Size)
	defer clear(buffer)
	return bytes.Clone(buffer), nil
}
