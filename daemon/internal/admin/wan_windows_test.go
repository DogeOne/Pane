package admin

import (
	"net/http"
	"testing"

	"pane/daemon/internal/crypto"
	"pane/daemon/internal/store"
)

func TestWANClient(t *testing.T) {
	dir := t.TempDir()
	settings := store.WANSettings{Enabled: true, CustomEndpoint: "home.example.com:1234"}
	srv, err := Listen(dir, "127.0.0.1:0", http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/wan/status":
			if r.Method != http.MethodGet || r.ContentLength != 0 {
				t.Error("GET expected")
			}
		case "/admin/wan/probe":
			if _, err := Read[struct{}](r); r.Method != http.MethodPost || err != nil {
				t.Error("expected empty authenticated POST", err)
			}
		case "/wan/update":
			patch, err := Read[WANUpdate](r)
			var got store.WANSettings
			patch.Apply(&got)
			if r.Method != http.MethodPost || err != nil || !got.Equal(settings) {
				t.Error(got, err)
			}
		default:
			t.Error(r.URL.Path)
		}
		Reply(w, WANStatus{Settings: settings, Port: 44771}, nil)
	}))
	if err != nil {
		t.Fatal(err)
	}
	defer srv.Close()
	go srv.Serve()
	c, err := Dial(dir)
	if err != nil {
		t.Fatal(err)
	}
	defer c.Close()
	if got, err := c.ProbeWAN(t.Context()); err != nil || got.Port != 44771 {
		t.Fatal(got, err)
	}
	if c.request(t.Context(), http.MethodGet, "admin/wan/probe", nil, nil) == nil {
		t.Fatal("GET probe accepted")
	}
	if got, err := c.WANStatus(t.Context()); err != nil || got.Port != 44771 {
		t.Fatal(got, err)
	}
	if got, err := c.UpdateWAN(t.Context(), settings); err != nil || !got.Settings.Equal(settings) {
		t.Fatal(got, err)
	}
	if c.request(t.Context(), http.MethodGet, "wan/update", nil, nil) == nil || c.Call(t.Context(), "wan/status", nil, nil) == nil {
		t.Fatal("unexpected HTTP methods accepted")
	}
	c.ep.Token = crypto.Nonce()
	if _, err = c.ProbeWAN(t.Context()); err == nil {
		t.Fatal("missing probe bearer check")
	}
	if _, err = c.WANStatus(t.Context()); err == nil {
		t.Fatal("missing GET bearer check")
	}
	if _, err = c.UpdateWAN(t.Context(), settings); err == nil {
		t.Fatal("missing update bearer check")
	}
}
