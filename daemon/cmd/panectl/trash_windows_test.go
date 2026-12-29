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
	requests := make(chan string, 2)
	srv, err := admin.Listen(dir, "127.0.0.1:0", http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		raw, err := io.ReadAll(r.Body)
		if err != nil {
			t.Error(err)
		}
		requests <- r.URL.Path + " " + string(raw)
		replies := map[string]string{
			"/trash/list":    `[{"id":"id","reviewRef":"ref"}]`,
			"/trash/restore": `{}`,
			"/trash/confirm": `{"recycled":["id"],"missing":[],"failed":[]}`,
			"/trash/prune":   `{"pruned":1}`,
		}
		admin.Reply(w, jsontext.Value(replies[r.URL.Path]), nil)
	}))
	if err != nil {
		t.Fatal(err)
	}
	defer srv.Close()
	go srv.Serve()
	for _, tc := range []struct{ args, request, output string }{
		{"list", `/trash/list {}`, `[{"id":"id","reviewRef":"ref"}]`},
		{"restore id", `/trash/restore {"id":"id"}`, `{}`},
		{"recycle id", `/trash/confirm {"ids":["id"],"reviewRefs":{"id":"ref"}}`, `{"recycled":["id"],"missing":[],"failed":[]}`},
		{"prune", `/trash/prune {}`, `{"pruned":1}`},
	} {
		var out bytes.Buffer
		args := append([]string{"--data-dir", dir, "trash"}, strings.Fields(tc.args)...)
		if err := run(t.Context(), args, strings.NewReader(""), &out); err != nil {
			t.Fatal(err)
		}
		if tc.args == "recycle id" && <-requests != "/trash/list {}" {
			t.Fatal("did not fetch review references")
		}
		if got := <-requests; got != tc.request || strings.TrimSpace(out.String()) != tc.output {
			t.Fatal(got, out.String())
		}
	}
	for _, args := range []string{"trash", "trash recycle", "trash restore", "trash list id", "trash prune id", "trash recycle-os id"} {
		if run(t.Context(), append([]string{"--data-dir", dir}, strings.Fields(args)...), strings.NewReader(""), io.Discard) == nil {
			t.Fatal("accepted", args)
		}
	}
}

func TestTrashPartialFailure(t *testing.T) {
	dir := t.TempDir()
	srv, err := admin.Listen(dir, "127.0.0.1:0", http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/trash/list" {
			admin.Reply(w, jsontext.Value(`[{"id":"a","reviewRef":"r1"},{"id":"b","reviewRef":"r2"}]`), nil)
			return
		}
		req, err := admin.Read[admin.RecycleRequest](r)
		if r.URL.Path != "/trash/confirm" || err != nil || req.ReviewRefs["a"] != "r1" || req.ReviewRefs["b"] != "r2" {
			t.Error(req, err)
		}
		admin.Reply(w, admin.RecycleResult{Recycled: []string{"a"}, Failed: []string{"b"}, Code: "review_stale"}, nil)
	}))
	if err != nil {
		t.Fatal(err)
	}
	defer srv.Close()
	go srv.Serve()
	var out bytes.Buffer
	err = run(t.Context(), []string{"--data-dir", dir, "trash", "recycle", "a", "b"}, strings.NewReader(""), &out)
	if err == nil || !strings.Contains(out.String(), `"recycled":["a"]`) || !strings.Contains(out.String(), "review_stale") {
		t.Fatal(out.String(), err)
	}
}
