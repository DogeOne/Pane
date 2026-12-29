package main

import (
	"bytes"
	"encoding/json/v2"
	"net/http"
	"sync"
	"testing"

	"pane/daemon/internal/admin"
	"pane/daemon/internal/updater"
)

func TestUpdateCommands(t *testing.T) {
	dir := t.TempDir()
	var mu sync.Mutex
	state := updater.Status{CurrentVersion: "1.1.0", State: "idle"}
	srv, err := admin.Listen(dir, "127.0.0.1:0", http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		defer mu.Unlock()
		switch r.URL.Path {
		case "/update/status":
			if r.Method != "GET" {
				t.Error("expected GET")
			}
			switch state.State {
			case "checking":
				state.State = "available"
			case "downloading":
				state.State = "launched"
			}
		case "/update/check":
			state.State = "checking"
		case "/update/install":
			if state.State != "available" {
				t.Error("missing check")
			}
			state.State = "downloading"
		default:
			t.Error(r.URL.Path)
		}
		admin.Reply(w, state, nil)
	}))
	if err != nil {
		t.Fatal(err)
	}
	defer srv.Close()
	go srv.Serve()
	for _, tc := range [][2]string{{"status", "idle"}, {"check", "available"}, {"install", "launched"}} {
		var out bytes.Buffer
		err := run(t.Context(), []string{"--data-dir", dir, "update", tc[0]}, nil, &out)
		var status updater.Status
		if err != nil || json.Unmarshal(out.Bytes(), &status) != nil || status.State != tc[1] {
			t.Fatal(tc, err, out.String())
		}
	}
	for _, args := range [][]string{{"update"}, {"update", "install", "path.exe"}, {"update", "check", "--url"}, {"update", "other"}} {
		if run(t.Context(), append([]string{"--data-dir", dir}, args...), nil, &bytes.Buffer{}) == nil {
			t.Fatal(args)
		}
	}
}
