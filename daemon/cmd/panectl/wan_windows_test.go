package main

import (
	"bytes"
	"encoding/json/v2"
	"io"
	"testing"

	"pane/daemon/internal/admin"
	"pane/daemon/internal/server"
	"pane/daemon/internal/store"
)

func TestWANCommands(t *testing.T) {
	dir := t.TempDir()
	s, err := server.Start(server.Config{DataDir: dir, PairAddr: "127.0.0.1:0", MTLSAddr: "127.0.0.1:0", DisableMDNS: true})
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
		if err := json.Unmarshal(out.Bytes(), &status); err != nil || !status.Settings.Equal(want) || status.Port == 0 || status.Firewall.Port != status.Port {
			t.Fatal(flags, out.String(), err)
		}
	}
	var w store.WANSettings
	command(w, "status")
	command(w, "probe", "--json")
	var probe bytes.Buffer
	if err := run(t.Context(), append(args, "probe"), nil, &probe); err != nil || !bytes.Contains(probe.Bytes(), []byte("信令 / Signaling  off")) {
		t.Fatal(probe.String(), err)
	}
	if run(t.Context(), append(args, "probe", "--stun=example.org:3478"), nil, io.Discard) == nil {
		t.Fatal("probe accepted new settings")
	}
	args[2] = "remote"
	w.SignalURL = "https://relay.example"
	w.STUNServers = []string{"stun:one.example:3478", "two.example:3478", "three.example:3478"}
	command(w, "--signal-url", w.SignalURL, "--stun", w.STUNServers[0], "--stun", "two.example:3478,three.example:3478")
	for _, flags := range [][]string{{"set", "--signal-url", "http://relay.example"}, {"--stun", "turn:abc:123"}, {"--signal-url", w.SignalURL, "--clear-signal-url"}} {
		if err := run(t.Context(), append(args, flags...), nil, io.Discard); err == nil {
			t.Fatal("accepted", flags)
		}
	}
	command(w, "status")
	w.SignalURL = ""
	w.STUNServers = nil
	command(w, "set", "--clear-signal-url", "--stun=")
	args[2] = "wan"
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
