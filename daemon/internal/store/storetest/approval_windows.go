// Package storetest builds test fixtures for the store and its callers.
package storetest

import (
	"bytes"
	"crypto/hmac"
	"crypto/rand"
	"crypto/sha256"
	"testing"
	"unsafe"

	"connect/daemon/internal/crypto"
	"golang.org/x/sys/windows"
)

// MachineSeal builds a machine-scoped pairing envelope and demonstrates that
// DPAPI can open it under the correct purpose, even for a different scope.
func MachineSeal(t testing.TB, purpose string) []byte {
	t.Helper()
	payload := make([]byte, 64)
	rand.Read(payload)
	defer clear(payload)
	entropy := sha256.Sum256([]byte("connect/v1/dpapi\x00" + purpose))
	in := windows.DataBlob{Size: uint32(len(payload)), Data: &payload[0]}
	extra := windows.DataBlob{Size: uint32(len(entropy)), Data: &entropy[0]}
	var out windows.DataBlob
	if err := windows.CryptProtectData(&in, nil, &extra, 0, nil, windows.CRYPTPROTECT_UI_FORBIDDEN|windows.CRYPTPROTECT_LOCAL_MACHINE, &out); err != nil {
		t.Fatal(err)
	}
	defer windows.LocalFree(windows.Handle(unsafe.Pointer(out.Data)))
	blob := bytes.Clone(unsafe.Slice(out.Data, out.Size))
	mac := hmac.New(sha256.New, payload[:32])
	mac.Write([]byte(purpose + "\x00"))
	mac.Write(blob)
	sealed := mac.Sum(blob)
	plain, err := crypto.Unseal(purpose, sealed)
	if err != nil {
		t.Fatal(err)
	}
	defer clear(plain)
	if !bytes.Equal(plain, payload[32:]) {
		t.Fatal("machine-protected envelope did not round trip")
	}
	return sealed
}
