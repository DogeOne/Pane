package admin

import (
	"context"
	"net/http"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"pane/daemon/internal/crypto"
	"pane/daemon/internal/pairing"
	"pane/daemon/internal/store"
)

func TestPrivateBootstrapAndRotation(t *testing.T) {
	dir := t.TempDir()
	var accepted atomic.Int32
	h := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { accepted.Add(1); Reply(w, ID{ID: "ok"}, nil) })
	for _, host := range []string{"0.0.0.0:0", "[::]:0", "192.168.1.1:0", "localhost:0"} {
		if _, err := Listen(dir, host, h); err == nil {
			t.Fatal(host)
		}
	}
	var old endpoint
	for range 2 {
		s, err := Listen(dir, "127.0.0.1:0", h)
		if err != nil {
			t.Fatal(err)
		}
		done := make(chan error, 1)
		go func() { done <- s.Serve() }()
		c, err := Dial(dir)
		if err != nil {
			t.Fatal(err)
		}
		if c.ep.Pin == old.Pin || c.ep.Token == old.Token {
			t.Fatal("credentials reused")
		}
		current := c.ep
		n := accepted.Load()
		c.ep.Token = crypto.Nonce()
		if c.Call(t.Context(), "status", nil, nil) == nil || accepted.Load() != n {
			t.Fatal("invalid bearer accepted")
		}
		c.ep = current
		var response ID
		if err = c.Call(t.Context(), "status", nil, &response); err != nil || response.ID != "ok" {
			t.Fatal(response, err)
		}
		c.Close()
		old = current
		if err = s.Close(); err != nil {
			t.Fatal(err)
		}
		<-done
		if _, err = Dial(dir); err == nil {
			t.Fatal("bootstrap left behind")
		}
	}
}

func TestLocalAdminHostBearerAndBodyLimit(t *testing.T) {
	dir := t.TempDir()
	var accepted atomic.Int32
	s, err := Listen(dir, "127.0.0.1:0", http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		accepted.Add(1)
		_, err := Read[struct{}](r)
		Reply(w, struct{}{}, err)
	}))
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	go s.Serve()
	c, err := Dial(dir)
	if err != nil {
		t.Fatal(err)
	}
	defer c.Close()
	token := "Bearer " + c.ep.Token
	boundary := "{}" + strings.Repeat(" ", (64<<10)-2)
	for _, tc := range []struct {
		name, host, auth, body string
		status                 int
	}{
		{"wrong host", "localhost", token, "{}", http.StatusForbidden},
		{"no token", c.ep.Address, "", "{}", http.StatusForbidden},
		{"wrong token", c.ep.Address, "Bearer " + crypto.Nonce(), "{}", http.StatusForbidden},
		{"oversized", c.ep.Address, token, boundary + " ", http.StatusRequestEntityTooLarge},
		{"chunked oversized", c.ep.Address, token, boundary + " ", http.StatusRequestEntityTooLarge},
		{"exact limit", c.ep.Address, token, boundary, http.StatusOK},
		{"chunked exact limit", c.ep.Address, token, boundary, http.StatusOK},
	} {
		t.Run(tc.name, func(t *testing.T) {
			req, err := http.NewRequestWithContext(t.Context(), http.MethodPost, "https://"+c.ep.Address+"/devices", strings.NewReader(tc.body))
			if err != nil {
				t.Fatal(err)
			}
			req.Host = tc.host
			if tc.auth != "" {
				req.Header.Set("Authorization", tc.auth)
			}
			if strings.HasPrefix(tc.name, "chunked ") {
				req.ContentLength = -1
			}
			res, err := c.http.Do(req)
			if err != nil {
				t.Fatal(err)
			}
			defer res.Body.Close()
			if res.StatusCode != tc.status {
				t.Fatal(res.Status)
			}
		})
	}
	if accepted.Load() != 2 {
		t.Fatal("unauthorized or oversized admin body accepted")
	}
}

func TestSASDecisionsAreTranscriptBound(t *testing.T) {
	db, err := store.OpenHost(t.TempDir() + "/auth.db")
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	p := NewPairing(pairing.NewHost(db))
	defer p.Close()
	if _, err = p.invite(InviteRequest{TTL: "6m"}); err == nil {
		t.Fatal("accepted long invite")
	}
	s, err := Listen(t.TempDir(), "127.0.0.1:0", p)
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	go s.Serve()
	c, err := Dial(filepath.Dir(s.path))
	if err != nil {
		t.Fatal(err)
	}
	defer c.Close()
	ctx, cancel := context.WithTimeout(t.Context(), 3*time.Second)
	defer cancel()
	var i pairing.Invite
	if err = c.Call(ctx, "pair/invite", InviteRequest{TTL: "1m"}, &i); err != nil {
		t.Fatal(err)
	}
	digest, _ := crypto.Digest(i)
	d := pairing.Comparison{InviteDigest: digest, PhoneDeviceID: "phone", TranscriptDigest: strings.Repeat("a", 64), SAS: "012345"}
	go func() {
		_, ok := p.Approve(ctx, d)
		if ok {
			t.Error("approved after explicit denial")
		}
		p.Finished(d, pairing.ErrApproval)
	}()
	var shown pairing.Comparison
	if err = c.Call(ctx, "pair/wait", ID{digest}, &shown); err != nil || shown != d {
		t.Fatal(shown, err)
	}
	shown.SAS = "111111"
	if c.Call(ctx, "pair/decide", Decision{shown, true}, nil) == nil {
		t.Fatal("wrong SAS accepted")
	}
	if err = c.Call(ctx, "pair/decide", Decision{d, false}, nil); err != nil {
		t.Fatal(err)
	}
}
