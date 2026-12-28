package main

import (
	"bytes"
	"context"
	"encoding/json/v2"
	"io"
	"testing"

	"pane/daemon/internal/admin"
	"pane/daemon/internal/server"
	"pane/daemon/internal/store"
)

func TestWANCommands(t *testing.T) {
	dir := t.TempDir()
	s, err := server.Start(server.Config{DataDir: dir, PairAddr: "127.0.0.1:0", MTLSAddr: "127.0.0.1:0", DisableMDNS: true,
		AgentRunner: func(context.Context, string, ...string) ([]byte, error) { return nil, io.EOF }})
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	args := []string{"--data-dir", dir, "wan"}
	command := func(want store.WANSettings, flags ...string) {
		t.Helper()
		var out bytes.Buffer
		if err := run(t.Context(), append(args, flags...), nil, &out); err != nil {
			t.Fatal(err)
		}
		var status admin.WANStatus
		if err := json.Unmarshal(out.Bytes(), &status); err != nil || status.Settings != want || status.Port == 0 || status.Firewall.Port != status.Port {
			t.Fatal(flags, out.String(), err)
		}
	}
	var w store.WANSettings
	command(w, "status")
	w.Enabled, w.AllowOverlay, w.CustomEndpoint = true, true, "home.example.com:443"
	command(w, "enable", "--overlay", "--endpoint", w.CustomEndpoint)
	w.AllowOverlay = false
	command(w, "set", "--overlay=false")
	w.CustomEndpoint = "[240e::1]:44771"
	command(w, "set", "--endpoint", w.CustomEndpoint)
	w.Enabled = false
	command(w, "disable")
	w.CustomEndpoint = ""
	command(w, "set", "--endpoint=")
	for _, bad := range [][]string{nil, {"status", "--overlay"}, {"disable", "--endpoint=x.y:5"}, {"set"}, {"set", "bad"}, {"enable", "--overlay=maybe"}, {"set", "--endpoint", "https://x.y:1"}, {"enable", "--unknown"}} {
		if err := run(t.Context(), append(args, bad...), nil, io.Discard); err == nil {
			t.Errorf("accepted %v", bad)
		}
	}
	command(w, "status")
}
