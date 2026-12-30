package server

import (
	"bytes"
	"context"
	"crypto/tls"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"testing"
	"time"

	"golang.org/x/net/http2"
	"pane/daemon/internal/admin"
	"pane/daemon/internal/crypto"
	"pane/daemon/internal/files"
	"pane/daemon/internal/netguard"
	"pane/daemon/internal/p2p"
	rd "pane/daemon/internal/remotedesktop"
	"pane/daemon/internal/signalrelay"
	"pane/daemon/internal/store"
	"pane/daemon/internal/transfer"
	"pane/daemon/internal/transport/mtls"
)

func tunnelHost(t *testing.T) (*Server, *admin.Client, *testDesktop, p2p.Config) {
	t.Helper()
	relay := httptest.NewServer(signalrelay.New(signalrelay.Config{}))
	t.Cleanup(relay.Close)
	s, a, f := remoteHost(t)
	phone, mailbox := rendezvousPhone(t, s, relay.URL)
	_, err := a.UpdateWAN(t.Context(), store.WANSettings{Enabled: true, SignalURL: relay.URL})
	must(t, err)
	return s, a, f, p2p.Config{DB: phone, Peer: s.db.LocalID(), Mailbox: mailbox, LoopbackOnly: true}
}

// Bind the client to this one PeerConnection. No TCP dial or reconnect
// fallback can hide a failed or revoked tunnel.
func tunnelPhone(t *testing.T, cfg p2p.Config, identity *crypto.Identity) (*phoneClient, *p2p.Bridge) {
	t.Helper()
	ctx, cancel := context.WithTimeout(t.Context(), 30*time.Second)
	t.Cleanup(cancel)
	host, err := cfg.DB.Peer(cfg.Peer)
	must(t, err)
	cfg.Channel, err = cfg.Mailbox.Channel(cfg.Peer, time.Now())
	must(t, err)
	// A fresh offer can share the previous session's A1 mailbox.
	_, cursor, err := cfg.Mailbox.Poll(ctx, cfg.Channel, 0, 0)
	must(t, err)
	b, err := p2p.DialTunnel(ctx, cfg)
	must(t, err)
	awaitPhone(t, ctx, cfg, cursor, b)
	stream, ok := b.Tunnel()
	if !ok || !stream.Allowed() || stream.PeerID() != host.ID {
		t.Fatal("missing authenticated host tunnel")
	}
	config, err := mtls.ClientTLSConfig(identity, host.Fingerprint)
	must(t, err)
	conn := tls.Client(stream, config)
	must(t, conn.HandshakeContext(ctx))
	cc, err := new(http2.Transport).NewClientConn(conn)
	must(t, err)
	t.Cleanup(func() { _ = cc.Close() })
	client := &http.Client{Transport: cc, Timeout: 15 * time.Second}
	return &phoneClient{t: t, addr: "pane.invalid", tls: config, http: client}, b
}

func TestP2PTunnelBusiness(t *testing.T) {
	s, a, f, cfg := tunnelHost(t)
	share := admin.Share{ID: "movies", Path: t.TempDir(), Permissions: files.Permissions{Browse: true, Stat: true, Preview: true, Download: true}}
	data := bytes.Repeat([]byte("file"), 192<<10)
	must(t, os.WriteFile(filepath.Join(share.Path, "clip.mp4"), data, 0600))
	must(t, a.Call(t.Context(), "share/add", share, nil))
	settings := enabled
	settings.AllowAudio = true
	must(t, a.Call(t.Context(), "remote-control/update", settings, nil))
	p, b := tunnelPhone(t, cfg, cfg.DB.Identity())
	var diag struct {
		Guard netguard.Connection `json:"netguard"`
	}
	p.raw("GET", "diagnostics", nil, &diag, 200)
	path := diag.Guard
	if path.State != "loopback" || !path.TransmissionAllowed || path.SelectedPair == nil ||
		path.SelectedPair.LocalType != "host" || path.SelectedPair.RemoteType != "host" {
		t.Fatal("missing selected pair", path)
	}
	p.do("POST", "/pair/challenge", nil, nil, 404)
	p.do("POST", "/wan/update", nil, nil, 404)
	var shares []files.Share
	p.raw("GET", "shares", nil, &shares, 200)
	if len(shares) != 1 || shares[0].ShareID != share.ID || shares[0].Permissions != share.Permissions {
		t.Fatal(shares)
	}
	var list page
	p.call("files/browse", map[string]any{"kind": "browse", "target": transfer.SharePath{ShareID: share.ID}}, &list)
	if len(list.Entries) != 1 || list.Entries[0].Name != "clip.mp4" {
		t.Fatal(list)
	}
	e := list.Entries[0]
	var part transfer.DownloadChunk
	p.call("files/download/chunk", transfer.Download{Kind: "download", FileID: e.FileID, Version: e.Version, Length: len(data)}, &part)
	var done transfer.DownloadComplete
	p.call("files/download/finish", transfer.FinishDownload{Kind: "finish_download", FileID: e.FileID, Version: e.Version}, &done)
	if part.Data != crypto.Encode(data) || part.SHA256 != crypto.SHA256(data) || done.WholeFileSHA256 != part.SHA256 {
		t.Fatal("download mismatch")
	}
	progress := store.Progress{ShareID: share.ID, RelativePath: e.Name, Version: e.Version, Position: 1000, Duration: 12000}
	p.raw("PUT", "playback/progress", progress, nil, 204)
	var saved store.SavedProgress
	p.raw("GET", "playback/progress?shareId=movies&relativePath=clip.mp4", nil, &saved, 200)
	if saved.Progress != progress {
		t.Fatal(saved)
	}

	var info rd.RemoteInfo
	p.raw("GET", "remote-desktop", nil, &info, 200)
	if !info.NativeEnabled || !info.AllowAudio || !info.AllowInput || !info.AllowClipboard {
		t.Fatal(info)
	}
	request := remoteRequest
	request.EnableAudio = true
	var session rd.SessionInfo
	p.raw("POST", "remote-desktop/session", request, &session, 200)
	id := session.SessionID
	remoteStream(t, p, id)
	getAudio(t, p, id)
	p.raw("POST", "remote-desktop/input", holdInputs(id), nil, 204)
	p.raw("POST", "remote-desktop/clipboard", map[string]string{"sessionId": id, "text": "over P2P"}, nil, 204)
	var clipboard map[string]string
	p.raw("GET", "remote-desktop/clipboard?sessionId="+id, nil, &clipboard, 200)
	if clipboard["text"] != "over P2P" || f.running.Load() != 1 || f.audio.running.Load() != 1 {
		t.Fatal("concurrent control, audio and video failed")
	}
	p.raw("POST", "remote-desktop/stop", map[string]string{"sessionId": id}, nil, 204)
	if s.RemoteControlActive() || f.running.Load() != 0 || f.audio.running.Load() != 0 || !f.released() {
		t.Fatal("remote desktop leaked resources")
	}
	p.raw("GET", "shares", nil, nil, 200)
	must(t, a.Call(t.Context(), "share/remove", admin.ID{ID: share.ID}, nil))
	awaitTunnelClose(t, b)
}

func TestP2PTunnelIdentityMismatch(t *testing.T) {
	s, _, _, cfg := tunnelHost(t)
	other := cfg
	other.DB, other.Mailbox = rendezvousDevice(t, s, s.wanSettings().SignalURL, "other")
	q, _ := tunnelPhone(t, other, other.DB.Identity())
	q.raw("GET", "diagnostics", nil, nil, 200)
	// Both keys are paired and valid independently. The signed offer was
	// from phone, but the inner TLS certificate belongs to other.
	p, bad := tunnelPhone(t, cfg, other.DB.Identity())
	p.raw("GET", "diagnostics", nil, nil, 403)
	p.raw("GET", "shares", nil, nil, 403)
	if s.ActiveConnections() != 1 {
		t.Fatal("mismatched peer created a business session")
	}
	// Replacing and revoking the first phone must leave the second alone.
	p, good := tunnelPhone(t, cfg, cfg.DB.Identity())
	awaitTunnelClose(t, bad)
	p.raw("GET", "shares", nil, nil, 200)
	if s.ActiveConnections() != 2 {
		t.Fatal("expected independent sessions")
	}
	must(t, s.business.RevokeDevice(cfg.DB.LocalID()))
	awaitTunnelClose(t, good)
	q.raw("GET", "shares", nil, nil, 200)
}

func TestP2PTunnelPathPolicy(t *testing.T) {
	s := &Server{wan: store.WANSettings{Enabled: true}}
	path := netguard.Connection{TransmissionAllowed: true, SelectedPair: &netguard.SelectedPair{LocalType: "prflx", RemoteType: "srflx"}}
	for _, state := range []string{netguard.IPv4, netguard.IPv6, netguard.Overlay} {
		path.State = state
		s.wan.AllowOverlay = false
		if s.allowTunnel(path) != (state != netguard.Overlay) {
			t.Fatal("incorrect overlay gate", state)
		}
		s.wan.AllowOverlay = true
		if !s.allowTunnel(path) {
			t.Fatal("rejected direct path", state)
		}
	}
	path.SelectedPair.RemoteType = "relay"
	if s.allowTunnel(path) {
		t.Fatal("relay accepted")
	}
	path.SelectedPair.RemoteType = "host"
	s.wan.Enabled = false
	if s.allowTunnel(path) {
		t.Fatal("disabled WAN accepted")
	}
}

func awaitTunnelClose(t *testing.T, b *p2p.Bridge) {
	t.Helper()
	select {
	case <-b.Done():
	case <-time.After(3 * time.Second):
		t.Fatal("revoked WebRTC tunnel stayed open")
	}
}

func TestP2PTunnelTeardown(t *testing.T) {
	for _, cause := range []string{"disable", "revoke", "replace", "shutdown"} {
		t.Run(cause, func(t *testing.T) {
			s, a, f, cfg := tunnelHost(t)
			must(t, a.Call(t.Context(), "remote-control/update", enabled, nil))
			p, b := tunnelPhone(t, cfg, cfg.DB.Identity())
			id := remoteStart(t, p)
			video := remoteStream(t, p, id)
			p.raw("POST", "remote-desktop/input", holdInputs(id), nil, 204)
			ended := make(chan struct{})
			go func() { _, _ = io.Copy(io.Discard, video.Body); close(ended) }()
			want := 0
			switch cause {
			case "disable":
				_, err := a.UpdateWAN(t.Context(), store.WANSettings{Enabled: false})
				must(t, err)
			case "revoke":
				must(t, s.business.RevokeDevice(cfg.DB.LocalID()))
			case "replace":
				next, _ := tunnelPhone(t, cfg, cfg.DB.Identity())
				next.raw("GET", "diagnostics", nil, nil, 200)
				want = 1
			case "shutdown":
				must(t, s.Close())
			}
			select {
			case <-ended:
			case <-time.After(3 * time.Second):
				t.Fatal("in-flight stream was not interrupted")
			}
			awaitTunnelClose(t, b)
			deadline := time.Now().Add(2 * time.Second)
			for {
				s.wanMu.Lock()
				active := len(s.wanClients)
				s.wanMu.Unlock()
				if active == want && s.ActiveConnections() == want && !s.RemoteControlActive() && f.running.Load() == 0 && f.released() {
					break
				}
				if time.Now().After(deadline) {
					t.Fatalf("leaked tunnel or capture: WAN %d, clients %d, captures %d", active, s.ActiveConnections(), f.running.Load())
				}
				time.Sleep(5 * time.Millisecond)
			}
		})
	}
}
