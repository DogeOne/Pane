package server

import (
	"net/http"
	"net/http/httptest"
	"testing"

	"pane/daemon/internal/admin"
	"pane/daemon/internal/crypto"
	"pane/daemon/internal/remotedesktop"
)

func TestRemoteDesktopHTTP(t *testing.T) {
	const path = "/v1/remote-desktop"
	rec := httptest.NewRecorder()
	(&client{device: "phone"}).remoteDesktop(rec, httptest.NewRequest("GET", path, nil))
	if rec.Code != http.StatusUnauthorized || rec.Body.Len() != 0 {
		t.Fatal("unbound request exposed remote desktop information")
	}

	x := setupPhone(t, false)
	raw, header := x.p.do("GET", path, nil, nil, 200)
	info, err := crypto.DecodeWire[remotedesktop.RemoteInfo](raw)
	must(t, err)
	if header.Get("Content-Type") != "application/json" || header.Get("Cache-Control") != "no-store" ||
		(info.SunshinePort != 47984 && info.SunshinePort != 47989) {
		t.Fatalf("unexpected remote desktop response %s %s", header, raw)
	}
	x.p.do("POST", path, nil, nil, 405)
	x.p.do("GET", path+"?port=80", nil, nil, 400)
	x.p.do("GET", path, []byte("{}"), nil, 400)
	for _, op := range []string{"overview", "session?sessionId=x", "stream?sessionId=x", "session/create", "session/send", "session/interrupt", "approval/decide"} {
		x.p.do("GET", "/v1/agents/"+op, nil, nil, 404)
		x.p.do("POST", "/v1/agents/"+op, []byte("{}"), nil, 404)
	}

	// Revocation closes the existing socket and rejects subsequent TLS
	// handshakes before the client can receive an HTTP response.
	must(t, x.a.Call(t.Context(), "revoke", admin.ID{ID: "phone"}, nil))
	if resp, err := x.p.http.Get("https://" + x.p.addr + path); err == nil {
		resp.Body.Close()
		t.Fatalf("revoked peer received %s", resp.Status)
	}
	connect(t, x.s.businessListener, x.key, x.pin).reject()
}
