package crypto

import (
	"bytes"
	"errors"
	"testing"
)

func TestSealedRecordsCannotSwapPurposes(t *testing.T) {
	data := bytes.Repeat([]byte{0x51}, 32)
	purposes := []string{"anchor/host", "identity/host/hostpin", "pair/host/hostpin/phone/phonepin"}
	for _, source := range purposes {
		sealed, err := Seal(source, data)
		if err != nil {
			t.Fatal(err)
		}
		for _, target := range purposes {
			got, err := Unseal(target, sealed)
			if source == target {
				if err != nil || !bytes.Equal(got, data) {
					t.Fatal("valid seal rejected", err)
				}
			} else if !errors.Is(err, ErrProtection) || got != nil {
				t.Fatalf("accepted %s as %s", source, target)
			}
		}
	}
}
