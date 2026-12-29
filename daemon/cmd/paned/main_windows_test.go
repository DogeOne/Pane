package main

import (
	"bytes"
	"context"
	"testing"
	"time"

	"pane/daemon/internal/admin"
	"pane/daemon/internal/server"
)

func TestVersion(t *testing.T) {
	var out bytes.Buffer
	if _, start := parseArgs([]string{"--version"}, &out); start || out.String() != "paned dev\n" {
		t.Fatalf("version: %q, start=%v", out.String(), start)
	}
}

func TestCommandShutdown(t *testing.T) {
	c := server.Config{DataDir: t.TempDir(), MTLSAddr: "127.0.0.1:0", PairAddr: "127.0.0.1:0", DisableMDNS: true}
	ctx, cancel := context.WithTimeout(t.Context(), 15*time.Second)
	defer cancel()
	done := make(chan error, 1)
	go func() { done <- run(ctx, c) }()
	for {
		if client, err := admin.Dial(c.DataDir); err == nil {
			err = client.Call(ctx, "status", nil, nil)
			client.Close()
			if err != nil {
				t.Fatal(err)
			}
			break
		}
		select {
		case err := <-done:
			t.Fatalf("stopped before ready: %v", err)
		case <-ctx.Done():
			t.Fatal("startup timeout")
		case <-time.After(15 * time.Millisecond):
		}
	}
	cancel()
	if err := <-done; err != nil {
		t.Fatal(err)
	}
	if _, err := admin.Dial(c.DataDir); err == nil {
		t.Fatal("admin record still present")
	}
}
