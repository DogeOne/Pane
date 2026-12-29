package main

import (
	"bytes"
	"testing"
)

func TestVersion(t *testing.T) {
	var out bytes.Buffer
	if _, addr := parseArgs([]string{"--version"}, &out); addr != "" || out.String() != "pane-signal dev\n" {
		t.Fatalf("version: %q, address=%q", out.String(), addr)
	}
}
