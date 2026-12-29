package main

import (
	"bytes"
	"io"
	"testing"

	"pane/daemon/internal/admin"
	"pane/daemon/internal/crypto"
	"pane/daemon/internal/server"
	"pane/daemon/internal/store"
)

func TestRemoteControlCommands(t *testing.T) {
	dir := t.TempDir()
	s, err := server.Start(server.Config{DataDir: dir, PairAddr: "127.0.0.1:0", MTLSAddr: "127.0.0.1:0", AdminAddr: "127.0.0.1:0", DisableMDNS: true})
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	args := []string{"--data-dir", dir, "remote-control"}
	audio := false
	check := func(enabled, input, clip bool, flags ...string) {
		t.Helper()
		var out bytes.Buffer
		if err := run(t.Context(), append(args, flags...), nil, &out); err != nil {
			t.Fatal(err)
		}
		status, err := crypto.DecodeWire[admin.RemoteControlStatus](out.Bytes())
		if err != nil || status.ActiveSession || status.Settings != (store.RemoteControlSettings{Enabled: enabled, AllowInput: input, AllowClipboard: clip, AllowAudio: audio}) {
			t.Fatal(flags, out.String(), err)
		}
	}
	check(false, true, true, "status")
	check(true, true, true, "enable")
	audio = true
	check(true, false, true, "enable", "--no-input", "--allow-audio=true")
	check(true, false, true, "status")
	audio = false
	check(true, false, true, "--allow-audio=false")
	check(true, true, true, "enable", "--allow-audio=false")
	check(true, false, true, "enable", "--no-input")
	check(true, true, false, "enable", "--no-clipboard")
	check(true, false, false, "enable", "--no-input", "--no-clipboard")
	check(true, false, false, "stop")
	check(false, false, false, "disable")
	for _, bad := range [][]string{nil, {"status", "junk"}, {"stop", "--no-input"}, {"enable", "--input"}, {"enable", "--no-input=false"}, {"enable", "--allow-audio"}, {"enable", "--allow-audio=1"}, {"enable", "junk"}, {"disable", "extra"}, {"invalid"}} {
		if err := run(t.Context(), append(args, bad...), nil, io.Discard); err == nil {
			t.Fatal("accepted", bad)
		}
	}
	check(false, false, false, "status")
}
