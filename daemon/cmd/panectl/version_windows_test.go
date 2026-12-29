package main

import (
	"bytes"
	"testing"
)

func TestVersion(t *testing.T) {
	var out bytes.Buffer
	if err := run(t.Context(), []string{"--version"}, nil, &out); err != nil || out.String() != "panectl dev\n" {
		t.Fatalf("version: %q, %v", out.String(), err)
	}
}
