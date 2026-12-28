package main

import (
	"bytes"
	"encoding/json/jsontext"
	"io"
	"net/http"
	"strings"
	"testing"

	"pane/daemon/internal/admin"
)

func TestTrashCommands(t *testing.T) {
	dir := t.TempDir()
	requests := make(chan string, 1)
	srv, err := admin.Listen(dir, "127.0.0.1:0", http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		raw, err := io.ReadAll(r.Body)
		if err != nil {
			t.Error(err)
		}
		requests <- r.URL.Path + " " + string(raw)
		replies := map[string]string{
			"/trash/list":       `[{"id":"id"}]`,
			"/trash/restore":    `{}`,
			"/trash/recycle-os": `{"recycled":["id"],"missing":[],"failed":[]}`,
			"/trash/prune":      `{"pruned":1}`,
		}
		admin.Reply(w, jsontext.Value(replies[r.URL.Path]), nil)
	}))
	if err != nil {
		t.Fatal(err)
	}
	defer srv.Close()
	go srv.Serve()
	for _, tc := range []struct{ args, request, output string }{
		{"list", `/trash/list {}`, `[{"id":"id"}]`},
		{"restore id", `/trash/restore {"id":"id"}`, `{}`},
		{"recycle id", `/trash/recycle-os {"ids":["id"]}`, `{"recycled":["id"],"missing":[],"failed":[]}`},
		{"prune", `/trash/prune {}`, `{"pruned":1}`},
	} {
		var out bytes.Buffer
		args := append([]string{"--data-dir", dir, "trash"}, strings.Fields(tc.args)...)
		if err := run(t.Context(), args, strings.NewReader(""), &out); err != nil {
			t.Fatal(err)
		}
		if got := <-requests; got != tc.request || strings.TrimSpace(out.String()) != tc.output {
			t.Fatal(got, out.String())
		}
	}
	for _, args := range []string{"trash", "trash recycle", "trash recycle id other", "trash restore", "trash list id", "trash prune id", "trash recycle-os id"} {
		if run(t.Context(), append([]string{"--data-dir", dir}, strings.Fields(args)...), strings.NewReader(""), io.Discard) == nil {
			t.Fatal("accepted", args)
		}
	}
}
