package server

import (
	"bytes"
	"context"
	"crypto/tls"
	"encoding/json/v2"
	"errors"
	"net"
	"net/http"
	"net/http/httptest"
	"net/netip"
	"os"
	"testing"
	"time"

	"golang.org/x/sys/windows"
	"pane/daemon/internal/admin"
	"pane/daemon/internal/crypto"
	"pane/daemon/internal/netguard"
	"pane/daemon/internal/remotedesktop"
	"pane/daemon/internal/signalrelay"
	"pane/daemon/internal/store"
	"pane/daemon/internal/transport/mtls"
)

func TestWANDiagnostics(t *testing.T) {
	relay := httptest.NewServer(signalrelay.New(signalrelay.Config{}))
	defer relay.Close()
	x := setupPhone(t, false)
	defer x.s.Close()
	status, err := x.a.WANStatus(t.Context())
	must(t, err)
	port := x.s.businessListener.Addr().(*net.TCPAddr).AddrPort().Port()
	if !status.Settings.Equal(store.WANSettings{}) || status.Port != port || len(status.Endpoints) != 0 || status.Firewall.Port != port {
		t.Fatal("default settings", status)
	}
	w := store.WANSettings{AllowOverlay: true, CustomEndpoint: "home.example.net:443", SignalURL: relay.URL, STUNServers: []string{localSTUN(t), localSTUN(t)}}
	for _, enabled := range []bool{false, true, false} {
		w.Enabled = enabled
		status, err := x.a.UpdateWAN(t.Context(), w)
		must(t, err)
		if !status.Settings.Equal(w) || status.Port != port || status.Firewall.SuggestedCommand == "" {
			t.Fatal(status)
		}
		b, _ := x.p.do("GET", "/v1/diagnostics", nil, nil, 200)
		var diag struct {
			RemoteAccess *remoteAccess `json:"remoteAccess"`
			Port         uint16        `json:"mtlsPort"`
			Guard        string        `json:"netguard"`
		}
		must(t, json.Unmarshal(b, &diag))
		r := diag.RemoteAccess
		if diag.Port != port || diag.Guard != "loopback" || bytes.Contains(b, []byte(`"capabilities":`)) || r == nil || r.Port != port ||
			r.Enabled != enabled || r.Endpoints == nil || bytes.Contains(b, []byte("New-NetFirewallRule")) {
			t.Fatalf("diagnostic shape: %s", b)
		}
		if enabled {
			if !r.WANSettings.Equal(w) || len(r.Endpoints) != 1 || r.Endpoints[0] != (netguard.RemoteEndpoint{Address: w.CustomEndpoint, Mode: netguard.IPv4, Port: port, Label: "Custom"}) {
				t.Fatal("custom endpoint missing", r)
			}
			deadline := time.Now().Add(5 * time.Second)
			for !r.SignalConnected || r.NATType != "cone" {
				if time.Now().After(deadline) {
					t.Fatal("signaling or NAT diagnostic missing", r)
				}
				time.Sleep(20 * time.Millisecond)
				b, _ = x.p.do("GET", "/v1/diagnostics", nil, nil, 200)
				must(t, json.Unmarshal(b, &diag))
				r = diag.RemoteAccess
			}
			x.s.wanMu.Lock()
			announcement := x.s.signals.snapshot()
			x.s.wanMu.Unlock()
			want := netip.AddrPortFrom(netip.MustParseAddr("203.0.113.44"), port)
			if len(announcement.Endpoints) != 2 || announcement.Endpoints[0].Address != want.String() {
				t.Fatal(announcement)
			}
		} else if !r.WANSettings.Equal(store.WANSettings{}) || r.SignalConnected || r.NATType != "unknown" || bytes.Contains(b, []byte("signalUrl")) || bytes.Contains(b, []byte("stunServers")) || len(r.Endpoints) != 0 || bytes.Contains(b, []byte(w.CustomEndpoint)) {
			t.Fatal("disabled diagnostics exposed addresses", r)
		}
	}
	if _, err = x.a.UpdateWAN(t.Context(), store.WANSettings{Enabled: true, CustomEndpoint: "bad url"}); err == nil || !x.s.wanSettings().Equal(w) {
		t.Fatal("invalid update changed policy")
	}
	x.p.do("POST", "/wan/update", nil, nil, 404)
	x.p.do("GET", "/wan/status", nil, nil, 404)
	for _, op := range []string{"check", "status", "install"} {
		method := "POST"
		if op == "status" {
			method = "GET"
		}
		for _, prefix := range []string{"/", "/v1/"} {
			x.p.do(method, prefix+"update/"+op, nil, nil, 404)
		}
	}
	state, err := x.a.Update(t.Context(), "status")
	must(t, err)
	if state.State != "idle" || state.CurrentVersion == "" {
		t.Fatal(state)
	}
	if _, err := x.a.Update(t.Context(), "install"); err == nil {
		t.Fatal("installer started before check")
	}
	if err := x.a.Call(t.Context(), "update/check", map[string]string{"url": "invalid"}, nil); err == nil {
		t.Fatal("accepted custom update origin")
	}
}

func TestWANOverlayDiagnostics(t *testing.T) {
	x := setupPhone(t, false)
	for _, addr := range []string{"100.64.1.5:44771", "[fd7a:115c:a1e0::42]:44771"} {
		for _, allow := range []bool{true, false} {
			w := store.WANSettings{Enabled: true, AllowOverlay: allow, CustomEndpoint: addr}
			status, err := x.a.UpdateWAN(t.Context(), w)
			must(t, err)
			saved, err := x.s.db.WANSettings()
			must(t, err)
			local, err := x.a.WANStatus(t.Context())
			must(t, err)
			if !saved.Equal(w) || !status.Settings.Equal(w) || !local.Settings.Equal(w) {
				t.Fatal("overlay gate changed saved settings", saved, status.Settings, local.Settings)
			}
			b, _ := x.p.do("GET", "/v1/diagnostics", nil, nil, 200)
			var diag struct {
				Remote remoteAccess `json:"remoteAccess"`
			}
			must(t, json.Unmarshal(b, &diag))
			r := diag.Remote
			if !r.Enabled || r.AllowOverlay != allow || r.Endpoints == nil {
				t.Fatal("wrong phone policy", r)
			}
			if allow {
				if r.CustomEndpoint != addr || len(r.Endpoints) != 1 || r.Endpoints[0].Address != addr || r.Endpoints[0].Mode != netguard.Overlay {
					t.Fatal("missing overlay endpoint", r)
				}
			} else if r.CustomEndpoint != "" || len(r.Endpoints) != 0 || bytes.Contains(b, []byte(addr)) ||
				len(status.Endpoints) != 0 || len(local.Endpoints) != 0 {
				t.Fatal("disabled overlay advertised", r, status.Endpoints, local.Endpoints)
			}
		}
	}
}

type wildcardAddrListener struct {
	net.Listener
}

func (l wildcardAddrListener) Addr() net.Addr {
	a := l.Listener.Addr().(*net.TCPAddr)
	return &net.TCPAddr{IP: net.IPv4zero, Port: a.Port}
}

func TestWANPairingAndWildcardLoopbackDenied(t *testing.T) {
	dir := t.TempDir()
	// Bind loopback so tests never trigger Windows Defender Firewall prompts,
	// while reporting a wildcard listener address to exercise wildcard loopback denial.
	s, err := Start(Config{
		DataDir:      dir,
		PairAddr:     "127.0.0.1:0",
		MTLSAddr:     "127.0.0.1:0",
		DisableMDNS:  true,
		wrapListener: func(ln net.Listener) net.Listener { return wildcardAddrListener{ln} },
	})
	must(t, err)
	defer s.Close()
	a, err := admin.Dial(dir)
	must(t, err)
	defer a.Close()
	_, err = a.UpdateWAN(t.Context(), store.WANSettings{Enabled: true, AllowOverlay: true})
	must(t, err)
	key, err := crypto.NewIdentity()
	must(t, err)
	must(t, s.db.Pair("paired", key.SPKI(), bytes.Repeat([]byte{1}, 32), time.Now()))
	for _, ln := range []net.Listener{s.pairListener, s.businessListener} {
		p := connect(t, ln, key, s.db.Identity().Fingerprint())
		p.addr = netip.AddrPortFrom(netip.MustParseAddr("127.0.0.1"), ln.Addr().(*net.TCPAddr).AddrPort().Port()).String()
		for _, proof := range []string{"wan,no-captive-portal", "overlay,no-captive-portal", "interfaces,routes,no-proxy,no-redirect"} {
			h := http.Header{"Pane-Direct-Evidence": {proof}, "Pane-Lan-Permission": {"granted"}}
			if ln == s.pairListener {
				p.do("POST", "/pair/challenge", nil, h, 403)
				p.do("POST", "/pair/response", nil, h, 403)
			} else {
				p.do("GET", "/v1/diagnostics", nil, h, 403)
				p.do("GET", "/v1/remote-desktop", nil, h, 403)
			}
		}
	}
}

func TestWANTuple(t *testing.T) {
	local, remote := netip.MustParseAddrPort("[240e::1]:44771"), netip.MustParseAddrPort("[2001:db8::2]:4567")
	h := http.Header{"Pane-Client-Endpoint": {remote.String()}, "Pane-Server-Endpoint": {local.String()}}
	if !wanTuple(h, netguard.IPv6, local, remote) {
		t.Fatal("native reverse tuple rejected")
	}
	h.Set("Pane-Client-Endpoint", "[2001:db8::3]:4567")
	if wanTuple(h, netguard.IPv6, local, remote) {
		t.Fatal("IPv6 mismatch accepted")
	}
	h.Set("Pane-Client-Endpoint", "192.168.2.3:3412")
	h.Set("Pane-Server-Endpoint", "192.0.2.2:443")
	local, remote = netip.MustParseAddrPort("192.168.1.3:44771"), netip.MustParseAddrPort("203.0.113.3:4242")
	if !wanTuple(h, netguard.IPv4, local, remote) {
		t.Fatal("translated IPv4 blocked")
	}
	h.Add("Pane-Server-Endpoint", "bad")
	if wanTuple(h, netguard.IPv4, local, remote) {
		t.Fatal("ambiguous endpoint")
	}
}

// Run the real paired TLS 1.3, HTTP/2, Winsock and watcher code. Only the
// Windows route classification is supplied by the test (no public NIC needed).
func wanPhone(t *testing.T, x *fixture, mode string) (*phoneClient, <-chan context.Context) {
	t.Helper()
	ln, err := net.Listen("tcp4", "127.0.0.1:0")
	must(t, err)
	admitted := make(chan context.Context, 8)
	next := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/v1/media/original-range" {
			admitted <- r.Context()
		}
		if r.URL.Path == "/v1/remote-desktop" || r.URL.Path == "/v1/media/original-range" {
			c := x.s.client(r.Context())
			if c == nil {
				panic(http.ErrAbortHandler)
			}
			defer c.requests.Done()
			c.handle(w, r)
			return
		}
		if r.URL.Path == "/stream" {
			admitted <- r.Context()
			w.WriteHeader(http.StatusOK)
			_ = http.NewResponseController(w).Flush()
			<-r.Context().Done()
			return
		}
		_, life := mtls.Link(r.Context())
		admitted <- life
		send(w, 200, r.Context().Value(pathKey{}))
	})
	service, err := mtls.NewServer(x.s.db, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		// The raw HTTP/2 backpressure fixture sends only pseudo-headers.
		if r.URL.Path == "/v1/media/original-range" {
			r.Header.Set("Pane-Direct-Evidence", "wan,no-captive-portal")
		}
		if !x.s.directWAN(w, r, ln, next, func(netip.Addr, netip.Addr, bool) string { return mode }) {
			w.WriteHeader(http.StatusForbidden)
		}
	}))
	must(t, err)
	done := make(chan struct{})
	go func() { defer close(done); _ = service.Serve(ln) }()
	t.Cleanup(func() { _ = service.Close(); _ = ln.Close(); <-done })
	if mode == netguard.IPv4 {
		other, err := crypto.NewIdentity()
		must(t, err)
		connect(t, ln, other, x.pin).reject()
		noCert := connect(t, ln, x.key, x.pin)
		noCert.tls.GetClientCertificate = func(*tls.CertificateRequestInfo) (*tls.Certificate, error) { return &tls.Certificate{}, nil }
		noCert.reject()
	}
	return connect(t, ln, x.key, x.pin), admitted
}

func TestWANFamilyInvalidatesBlockedWrites(t *testing.T) {
	x := setupPhone(t, false)
	_, err := x.a.UpdateWAN(t.Context(), store.WANSettings{Enabled: true})
	must(t, err)
	v4, admitted := wanPhone(t, x, netguard.IPv4)
	for _, family := range []uint16{windows.AF_INET, windows.AF_UNSPEC} {
		stream := v4.stalled(x.p.stat())
		active := <-admitted
		x.s.network.Changed(windows.AF_INET6)
		// A PING must still round trip while the response is out of credit.
		stream.checkAlive()
		if active.Err() != nil {
			t.Fatal("IPv6 churn cancelled the IPv4 stream")
		}
		x.s.network.Changed(family)
		if last := x.s.last.Load(); last == nil || last.State != netguard.Paused || last.TransmissionAllowed {
			t.Fatalf("permit did not pause immediately: %+v", last)
		}
		select {
		case <-active.Done():
		case <-time.After(2 * time.Second):
			t.Fatal("blocked write did not stop")
		}
		must(t, stream.conn.SetDeadline(time.Now().Add(2*time.Second)))
		if frame, err := stream.ReadFrame(); err == nil || errors.Is(err, os.ErrDeadlineExceeded) {
			t.Fatalf("expected prompt socket close, got %v, %v", frame, err)
		}
		awaitRelease(t, x.s, x.share.Path)
	}
}

func TestWANOnlyEvidence(t *testing.T) {
	for _, tc := range []struct {
		values []string
		only   bool
	}{
		{nil, false},
		{[]string{"interfaces,routes,no-proxy,no-redirect"}, false},
		{[]string{"wan,no-captive-portal"}, true},
		{[]string{"overlay,no-captive-portal"}, true},
		{[]string{"wan,no-captive-portal", "interfaces,routes,no-proxy,no-redirect"}, false},
	} {
		if wanOnly(http.Header{"Pane-Direct-Evidence": tc.values}) != tc.only {
			t.Fatal(tc)
		}
	}
	x := setupPhone(t, false)
	x.p.do("GET", "/v1/diagnostics", nil, http.Header{"Pane-Direct-Evidence": {"wan,no-captive-portal"}}, 200)
}

func TestWANAdmissionAndRevocation(t *testing.T) {
	x := setupPhone(t, false)
	update := func(enabled, overlay bool) {
		t.Helper()
		_, err := x.a.UpdateWAN(t.Context(), store.WANSettings{Enabled: enabled, AllowOverlay: overlay})
		must(t, err)
	}
	const wan = "wan,no-captive-portal"
	const mesh = "overlay,no-captive-portal"
	const legacy = "interfaces,routes,no-proxy,no-redirect"
	headers := func(proof string) http.Header { return http.Header{"Pane-Direct-Evidence": {proof}} }
	denied := func(p *phoneClient, h http.Header) {
		t.Helper()
		p.do("GET", "/v1/diagnostics", nil, h, 403)
		p.do("GET", "/v1/remote-desktop", nil, h, 403)
	}
	accepted := func(p *phoneClient, life <-chan context.Context, mode, proof string) context.Context {
		t.Helper()
		b, _ := p.do("GET", "/v1/diagnostics", nil, headers(proof), 200)
		var c netguard.Connection
		must(t, json.Unmarshal(b, &c))
		if c.Kind != "connection" || !c.TransmissionAllowed || c.State != mode || c.LANPermission != "not_required" || c.Evidence == nil || !c.Evidence.RoutesVerified {
			t.Fatal("missing WAN proof", c)
		}
		raw, _ := p.do("GET", "/v1/remote-desktop", nil, headers(proof), 200)
		_, err := crypto.DecodeWire[remotedesktop.RemoteInfo](raw)
		must(t, err)
		return <-life
	}
	closed := func(life context.Context) {
		t.Helper()
		select {
		case <-life.Done():
		case <-time.After(2 * time.Second):
			t.Fatal("revoked TCP socket remained open")
		}
	}
	if x.s.admitWAN(httptest.NewRequest("GET", "/", nil), x.s.businessListener, nil) != nil {
		t.Fatal("unauthenticated request admitted")
	}
	v6, l6 := wanPhone(t, x, netguard.IPv6)
	denied(v6, headers(wan))
	update(true, false)
	v4, l4 := wanPhone(t, x, netguard.IPv4)
	overlay, lo := wanPhone(t, x, netguard.Overlay)
	denied(v4, nil)
	denied(v4, headers("wan"))
	denied(v4, headers(mesh))
	denied(v4, http.Header{"Pane-Direct-Evidence": {wan, legacy}})
	denied(overlay, headers(mesh))
	denied(overlay, headers(wan))
	four := accepted(v4, l4, netguard.IPv4, wan)
	six := accepted(v6, l6, netguard.IPv6, legacy)
	denied(v4, nil)
	update(true, true)
	tunnel := accepted(overlay, lo, netguard.Overlay, mesh)
	update(true, false)
	closed(tunnel)
	if four.Err() != nil || six.Err() != nil {
		t.Fatal("overlay revocation closed physical sockets")
	}
	if accepted(v4, l4, netguard.IPv4, wan) != four {
		t.Fatal("physical TCP link changed")
	}
	req, err := http.NewRequestWithContext(t.Context(), "GET", "https://"+v4.addr+"/stream", nil)
	must(t, err)
	req.Header = headers(wan)
	stream, err := v4.http.Do(req)
	must(t, err)
	defer stream.Body.Close()
	if stream.StatusCode != http.StatusOK {
		t.Fatal(stream.Status)
	}
	active := <-l4
	update(false, false)
	closed(active)
	closed(four)
	closed(six)
	denied(v4, headers(wan))
	x.p.do("GET", "/v1/diagnostics", nil, nil, 200)
	update(true, false)
	fresh := accepted(v4, l4, netguard.IPv4, wan)
	must(t, x.a.Call(t.Context(), "revoke", admin.ID{ID: "phone"}, nil))
	closed(fresh)
	v4.reject()
}

func TestWANFieldUpdatesPreserveDisable(t *testing.T) {
	s, a := launch(t, t.TempDir())
	defer s.Close()
	ctx := t.Context()
	_, err := a.UpdateWAN(ctx, store.WANSettings{Enabled: true, AllowOverlay: true})
	must(t, err)
	edit := admin.WANUpdate{CustomEndpoint: new("new.example:443")}
	_, err = a.PatchWAN(ctx, admin.WANUpdate{Enabled: new(false)})
	must(t, err)
	_, err = a.PatchWAN(ctx, admin.WANUpdate{SignalURL: new("https://home.example"), STUNServers: &[]string{"one.example:3478"}})
	must(t, err)
	status, err := a.PatchWAN(ctx, edit)
	must(t, err)
	w := status.Settings
	if w.Enabled || !w.AllowOverlay || w.CustomEndpoint != *edit.CustomEndpoint || w.SignalURL == "" || len(w.STUNServers) != 1 {
		t.Fatal(w)
	}
	status, err = a.PatchWAN(ctx, admin.WANUpdate{SignalURL: new(""), STUNServers: &[]string{}})
	must(t, err)
	if status.Settings.Enabled || status.Settings.SignalURL != "" || len(status.Settings.STUNServers) != 0 {
		t.Fatal(status)
	}
	if _, err = a.PatchWAN(ctx, admin.WANUpdate{}); err == nil {
		t.Fatal("accepted empty patch")
	}
}
