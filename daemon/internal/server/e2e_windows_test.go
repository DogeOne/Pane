package server

import (
	"bufio"
	"bytes"
	"context"
	"crypto/tls"
	"encoding/json/v2"
	"errors"
	"io"
	"net"
	"net/http"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"golang.org/x/net/http2"
	"golang.org/x/net/http2/hpack"
	"pane/daemon/internal/admin"
	"pane/daemon/internal/crypto"
	"pane/daemon/internal/events"
	"pane/daemon/internal/files"
	"pane/daemon/internal/media"
	"pane/daemon/internal/pairing"
	"pane/daemon/internal/scheduler"
	"pane/daemon/internal/signaling"
	"pane/daemon/internal/store"
	"pane/daemon/internal/transport/mtls"
)

func must(t *testing.T, err error) {
	t.Helper()
	if err != nil {
		t.Fatal(err)
	}
}

func launch(t *testing.T, dir string) (*Server, *admin.Client) {
	t.Helper()
	tool, err := exec.LookPath("ffmpeg.exe")
	must(t, err)
	s, err := Start(Config{DataDir: dir, PairAddr: "127.0.0.1:0", MTLSAddr: "127.0.0.1:0", DisableMDNS: true, FFmpegDir: filepath.Dir(tool)})
	must(t, err)
	t.Cleanup(func() { must(t, s.Close()) })
	c, err := admin.Dial(dir)
	must(t, err)
	t.Cleanup(c.Close)
	return s, c
}

type phoneClient struct {
	t    *testing.T
	addr string
	http *http.Client
	tls  *tls.Config
}

func connect(t *testing.T, l net.Listener, key *crypto.Identity, pin string) *phoneClient {
	t.Helper()
	cfg, err := mtls.ClientTLSConfig(key, pin)
	must(t, err)
	h := &http.Client{Transport: &http.Transport{TLSClientConfig: cfg, ForceAttemptHTTP2: true}, Timeout: 35 * time.Second}
	t.Cleanup(h.CloseIdleConnections)
	return &phoneClient{t, l.Addr().String(), h, cfg}
}
func (p *phoneClient) reject() {
	p.t.Helper()
	// TLS 1.3 can return from the client handshake before the server
	// rejects the certificate. Read the alert before involving net/http,
	// which can wrap it in a generic HTTP/2 connection error.
	raw, err := net.DialTimeout("tcp", p.addr, 5*time.Second)
	must(p.t, err)
	defer raw.Close()
	must(p.t, raw.SetDeadline(time.Now().Add(5*time.Second)))
	conn := tls.Client(raw, p.tls.Clone())
	err = conn.Handshake()
	if err == nil {
		var n int
		n, err = conn.Read(make([]byte, 1))
		if n != 0 {
			p.t.Fatal("application bytes before authentication")
		}
	}
	if err == nil || errors.Is(err, os.ErrDeadlineExceeded) || !strings.Contains(err.Error(), "remote error: tls:") {
		p.t.Fatalf("missing server TLS alert: %v", err)
	}
	res, err := p.http.Get("https://" + p.addr + "/v1/diagnostics")
	if res != nil || err == nil {
		p.t.Fatalf("expected TLS rejection, got %v %v", res, err)
	}
}

func (p *phoneClient) do(method, path string, data []byte, headers http.Header, status int) ([]byte, http.Header) {
	t := p.t
	t.Helper()
	req, err := http.NewRequestWithContext(t.Context(), method, "https://"+p.addr+path, bytes.NewReader(data))
	must(t, err)
	if headers != nil {
		req.Header = headers
	}
	res, err := p.http.Do(req)
	must(t, err)
	defer res.Body.Close()
	b, err := io.ReadAll(res.Body)
	must(t, err)
	if res.StatusCode != status || res.ProtoMajor != 2 || res.TLS.Version != tls.VersionTLS13 || res.TLS.NegotiatedProtocol != "h2" {
		t.Fatalf("%s: %s %s %.300s", path, res.Status, res.Proto, b)
	}
	return b, res.Header
}

func (p *phoneClient) raw(method, path string, body, out any, status int) {
	p.t.Helper()
	var b []byte
	if body != nil {
		var err error
		b, err = json.Marshal(body)
		must(p.t, err)
	}
	b, _ = p.do(method, "/v1/"+path, b, nil, status)
	if out != nil {
		must(p.t, json.Unmarshal(b, out))
	}
}

func wire(t *testing.T, lane string, body any) ([]byte, string) {
	t.Helper()
	payload, err := json.Marshal(body)
	must(t, err)
	id := crypto.Nonce()
	data, err := scheduler.Encode(scheduler.Message{Version: 1, Lane: lane, MessageID: crypto.Nonce(), RequestID: id, Payload: payload})
	must(t, err)
	return data, id
}

func (p *phoneClient) post(path, lane string, body, out any, status int, h http.Header) http.Header {
	t := p.t
	t.Helper()
	data, id := wire(t, lane, body)
	b, headers := p.do("POST", path, data, h, status)
	if out != nil {
		m, err := scheduler.Decode(b)
		must(t, err)
		if m.RequestID != id {
			t.Fatal("request ID mismatch")
		}
		must(t, json.Unmarshal(m.Payload, out, json.RejectUnknownMembers(true)))
	}
	return headers
}

func (p *phoneClient) call(path string, body, out any) {
	p.t.Helper()
	lane := scheduler.Control
	switch {
	case strings.HasPrefix(path, "media/"):
		lane = scheduler.Playback
	case strings.HasPrefix(path, "files/download/") || strings.HasPrefix(path, "files/upload/") && path != "files/upload/commit":
		lane = scheduler.Transfer
	}
	p.post("/v1/"+path, lane, body, out, 200, nil)
}

func pairPhone(t *testing.T, s *Server, a *admin.Client, id string, key *crypto.Identity, cli string) (string, []byte) {
	t.Helper()
	approved := approvePhone(t, s, a, id, key, cli, nil)
	if approved.header.Get("Pane-Pairing-Ack") != "" {
		t.Fatal("unsolicited pairing acknowledgement")
	}
	secret, err := approved.phone.Finish(approved.confirm, time.Now())
	must(t, err)
	return approved.pin, secret
}

type approvedPhone struct {
	phone   *pairing.Phone
	pin     string
	display pairing.Comparison
	confirm pairing.Confirmation
	header  http.Header
}

func approvePhone(t *testing.T, s *Server, a *admin.Client, id string, key *crypto.Identity, cli string, negotiation http.Header) approvedPhone {
	t.Helper()
	ctx, cancel := context.WithTimeout(t.Context(), 40*time.Second)
	defer cancel()
	hint := s.pairListener.Addr().String()
	var invite pairing.Invite
	var cmd *exec.Cmd
	var scan *bufio.Reader
	var input io.WriteCloser
	if cli != "" {
		cmd = exec.CommandContext(ctx, cli, "--data-dir", s.dir, "pair", "--ttl", "5m", "--lan-hint", hint)
		stdout, err := cmd.StdoutPipe()
		must(t, err)
		input, err = cmd.StdinPipe()
		must(t, err)
		must(t, cmd.Start())
		scan = bufio.NewReader(stdout)
		line, err := scan.ReadBytes('\n')
		must(t, err)
		invite, err = crypto.DecodeWire[pairing.Invite](line)
		must(t, err)
		uri, err := scan.ReadString('\n')
		must(t, err)
		data, err := crypto.Canonical(invite)
		must(t, err)
		if strings.TrimSpace(uri) != "pane://pair?invite="+crypto.Encode(data) {
			t.Fatal("bad pairing URI")
		}
	} else {
		must(t, a.Call(ctx, "pair/invite", admin.InviteRequest{TTL: "5m", Hint: hint}, &invite))
	}
	if len(invite.LANHints) != 1 || invite.LANHints[0] != hint || !invite.SingleUse {
		t.Fatal("bad invite")
	}
	phone, err := pairing.NewPhone(id, key, invite, time.Now())
	must(t, err)
	p := connect(t, s.pairListener, key, invite.HostKeyFingerprint)
	defer p.http.CloseIdleConnections()
	p.do("GET", "/v1/diagnostics", nil, nil, 403)
	p.do("POST", "/v1/shares", nil, nil, 403)
	p.do("POST", "/pair/confirm", nil, nil, 403)
	headers := http.Header{}
	headers.Set("Pane-Phone-Id", id)
	headers.Set("Pane-Phone-Nonce", phone.Nonce())
	var challenge pairing.Challenge
	hdr := p.post("/pair/challenge", "control", invite, &challenge, 200, headers)
	p.post("/pair/challenge", "control", invite, nil, 403, headers)
	response, comparison, err := phone.Respond(challenge, hdr.Get("Pane-Host-Signature"), time.Now())
	must(t, err)
	if len(comparison.SAS) != 6 {
		t.Fatal("invalid SAS")
	}
	ready := make(chan error, 1)
	if cmd == nil {
		go func() {
			var shown pairing.Comparison
			if err := a.Call(ctx, "pair/wait", admin.ID{ID: challenge.InviteDigest}, &shown); err != nil {
				ready <- err
				return
			}
			if shown != comparison {
				ready <- errors.New("SAS mismatch")
				return
			}
			ready <- a.Call(ctx, "pair/decide", admin.Decision{Comparison: shown, Approve: true}, nil)
		}()
	} else {
		go func() {
			var err error
			for {
				var line string
				line, err = scan.ReadString('\n')
				if err != nil || strings.Contains(line, "核对码") {
					if err == nil && strings.TrimSpace(line) != "设备 "+id+"  核对码 "+comparison.SAS {
						err = errors.New("SAS mismatch")
					}
					break
				}
			}
			if _, e := s.db.Peer(id); e == nil {
				err = errors.New("paired before SAS confirmation")
			}
			if err == nil {
				_, err = io.WriteString(input, "yes\n")
			}
			_ = input.Close()
			_, drainErr := io.Copy(io.Discard, scan)
			ready <- errors.Join(err, drainErr, cmd.Wait())
		}()
	}
	var confirm pairing.Confirmation
	hdr = p.post("/pair/response", "control", response, &confirm, 200, negotiation)
	must(t, <-ready)
	return approvedPhone{phone, invite.HostKeyFingerprint, comparison, confirm, hdr}
}

func video(t *testing.T, root string) []byte {
	t.Helper()
	file := filepath.Join(root, "movie.mp4")
	syntheticMP4(t, file, "12")
	data, err := os.ReadFile(file)
	must(t, err)
	return data
}

func syntheticMP4(t *testing.T, file, seconds string) {
	t.Helper()
	cmd := exec.CommandContext(t.Context(), "ffmpeg", "-nostdin", "-v", "error", "-f", "lavfi", "-i", "testsrc2=size=320x180:rate=24:duration="+seconds, "-c:v", "libx264", "-preset", "ultrafast", "-g", "24", "-pix_fmt", "yuv420p", file)
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatal(err, string(out))
	}
}

func (p *phoneClient) stat() media.Source {
	p.t.Helper()
	return p.statFile("movie.mp4")
}

func (p *phoneClient) statFile(name string) media.Source {
	p.t.Helper()
	var e files.Entry
	p.call("files/stat", map[string]any{"kind": "stat", "target": map[string]string{"shareId": "movies", "relativePath": name}}, &e)
	return media.Source{FileID: e.FileID, Version: e.Version}
}

func (p *phoneClient) start(src media.Source) media.FMP4Segment {
	p.t.Helper()
	req := media.StartPlayback{Kind: "start_playback", Source: src, Mode: "transcode", Quality: "480p", AudioTrack: "none", SubtitleTrack: "none", Delivery: media.FMP4()}
	var init media.FMP4Segment
	p.call("media/start", req, &init)
	if init.Sequence != 0 || init.Type != "init" || init.SessionID == "" {
		p.t.Fatal("missing init")
	}
	return init
}

type blockedStream struct {
	*http2.Framer
	p     *phoneClient
	conn  *tls.Conn
	id    string
	first []byte
	epoch string
}

func (p *phoneClient) stalled(src media.Source) *blockedStream {
	return p.stall("original-range", media.OriginalRange{Kind: "original_range", Source: src, Length: 128 << 10})
}

func (s *blockedStream) request(stream uint32, path string, data []byte) {
	t := s.p.t
	t.Helper()
	var b bytes.Buffer
	enc := hpack.NewEncoder(&b)
	for _, field := range []hpack.HeaderField{{Name: ":method", Value: "POST"}, {Name: ":scheme", Value: "https"}, {Name: ":authority", Value: s.p.addr}, {Name: ":path", Value: "/v1/" + path}} {
		must(t, enc.WriteField(field))
	}
	must(t, s.WriteHeaders(http2.HeadersFrameParam{StreamID: stream, BlockFragment: b.Bytes(), EndHeaders: true}))
	must(t, s.WriteData(stream, true, data))
}

// Hold a real HTTP/2 response at the 64-byte stream window.
func (p *phoneClient) stall(path string, body any) *blockedStream {
	p.t.Helper()
	return p.stallRequest("media/"+path, scheduler.Playback, body)
}

func (p *phoneClient) stallRequest(path, lane string, body any) *blockedStream {
	t := p.t
	t.Helper()
	conn, err := tls.Dial("tcp", p.addr, p.tls)
	must(t, err)
	t.Cleanup(func() { conn.Close() })
	must(t, conn.SetDeadline(time.Now().Add(30*time.Second)))
	_, err = io.WriteString(conn, http2.ClientPreface)
	must(t, err)
	fr := http2.NewFramer(conn, conn)
	must(t, fr.WriteSettings(http2.Setting{ID: http2.SettingInitialWindowSize, Val: 64}))
	fr.ReadMetaHeaders = hpack.NewDecoder(4096, nil)
	s := &blockedStream{Framer: fr, p: p, conn: conn}
	s.id, s.first = s.block(1, path, lane, body)
	return s
}

func (s *blockedStream) block(streamID uint32, path, lane string, body any) (string, []byte) {
	t := s.p.t
	t.Helper()
	must(t, s.conn.SetDeadline(time.Now().Add(30*time.Second)))
	data, id := wire(t, lane, body)
	s.request(streamID, path, data)
	for {
		frame, err := s.ReadFrame()
		must(t, err)
		switch f := frame.(type) {
		case *http2.SettingsFrame:
			if !f.IsAck() {
				must(t, s.WriteSettingsAck())
			}
		case *http2.MetaHeadersFrame:
			if f.StreamID != streamID || f.PseudoValue("status") != "200" {
				t.Fatal("unexpected status", f.PseudoValue("status"))
			}
		case *http2.DataFrame:
			if f.StreamID != streamID || len(f.Data()) != 64 || f.StreamEnded() {
				t.Fatal("expected incomplete response on stream", streamID)
			}
			must(t, s.conn.SetDeadline(time.Now().Add(5*time.Second)))
			return id, bytes.Clone(f.Data())
		case *http2.RSTStreamFrame:
			t.Fatal("premature reset")
		}
	}
}

func awaitRelease(t *testing.T, s *Server, root string) {
	t.Helper()
	until := time.Now().Add(3 * time.Second)
	for time.Now().Before(until) {
		if s.power.Active() == 0 {
			f, err := os.OpenFile(filepath.Join(root, "movie.mp4"), os.O_WRONLY, 0)
			if err == nil {
				must(t, f.Close())
				return
			}
		}
		time.Sleep(15 * time.Millisecond)
	}
	t.Fatalf("file handle or lease leaked, leases=%d", s.power.Active())
}

func TestOfflineLAN(t *testing.T) {
	dir, root := t.TempDir(), t.TempDir()
	videoBytes := video(t, root)
	s, a := launch(t, dir)
	share := admin.Share{ID: "movies", Path: root, Permissions: files.Permissions{Browse: true, Stat: true, Search: true, Preview: true, Download: true}}
	must(t, a.Call(t.Context(), "share/add", share, nil))
	key, err := crypto.NewIdentity()
	must(t, err)
	pin, secret := pairPhone(t, s, a, "phone", key, "")
	defer clear(secret)
	unknown, err := crypto.NewIdentity()
	must(t, err)
	connect(t, s.businessListener, unknown, pin).reject()
	missing := connect(t, s.businessListener, unknown, pin)
	missing.tls.GetClientCertificate = nil
	missing.reject()
	p := connect(t, s.businessListener, key, pin)
	var diag map[string]any
	p.raw("GET", "diagnostics", nil, &diag, 200)
	if diag["hostKeyFingerprint"] != pin || diag["remoteAccess"] == nil || diag["lifecycle"] == nil || diag["netguard"] == nil {
		t.Fatal("diagnostics incomplete")
	}
	var shares []files.Share
	p.raw("GET", "shares", nil, &shares, 200)
	if len(shares) != 1 || shares[0].Permissions != share.Permissions || shares[0].OverlapPolicy != "strictest_wins" {
		t.Fatal(shares)
	}
	target := map[string]string{"shareId": "movies", "relativePath": ""}
	var list page
	p.call("files/browse", map[string]any{"kind": "browse", "target": target}, &list)
	if len(list.Entries) != 1 || list.Entries[0].Name != "movie.mp4" {
		t.Fatal(list)
	}
	src := p.stat()
	if src.Version != list.Entries[0].Version || src.Version.Size != int64(len(videoBytes)) {
		t.Fatal("stat mismatch")
	}
	for _, offset := range []int64{0, src.Version.Size / 2} {
		var b media.OriginalBytes
		p.call("media/original-range", media.OriginalRange{Kind: "original_range", Source: src, Offset: offset, Length: 8192}, &b)
		data, err := crypto.Decode(b.Data)
		must(t, err)
		if !bytes.Equal(data, videoBytes[offset:offset+8192]) || b.Offset != offset {
			t.Fatal("bad range")
		}
	}
	var tail media.OriginalBytes
	p.call("media/tail-read", media.TailRead{Kind: "tail_read", Source: src, Length: 128}, &tail)
	data, err := crypto.Decode(tail.Data)
	must(t, err)
	if !bytes.Equal(data, videoBytes[len(videoBytes)-128:]) || tail.Offset != src.Version.Size-128 {
		t.Fatal("bad tail")
	}
	var info map[string]any
	p.raw("POST", "media/probe", src, &info, 200)
	if info["durationMs"].(float64) < 11000 {
		t.Fatal("bad probe")
	}
	init := p.start(src)
	if s.power.Active() < 1 {
		t.Fatal("no playback lease")
	}
	var seg media.FMP4Segment
	p.call("media/fmp4-get", media.FMP4Get{Kind: "fmp4_get", SessionID: init.SessionID, Sequence: 1}, &seg)
	if seg.Type != "media" || seg.Sequence != 1 || seg.SessionID != init.SessionID {
		t.Fatal("bad media")
	}
	p.call("media/position", media.Position{Kind: "position", SessionID: init.SessionID, Timeline: seg.Timeline}, &media.Position{})
	p.raw("POST", "media/stop", map[string]string{"sessionId": init.SessionID}, nil, 204)
	awaitRelease(t, s, root)

	progress := store.Progress{ShareID: "movies", RelativePath: "movie.mp4", Version: src.Version, Position: 4678, Duration: 12000}
	p.raw("PUT", "playback/progress", progress, nil, 204)
	must(t, s.Publish(t.Context(), "phone", events.Event{Agent: "codex", DedupeKey: "done", Delivery: events.DirectOnly, EventType: events.Completed}))
	must(t, s.Close())
	a.Close()
	s, a = launch(t, dir)
	p = connect(t, s.businessListener, key, pin)
	path := "playback/progress?shareId=movies&relativePath=" + url.QueryEscape("movie.mp4")
	var restored store.SavedProgress
	p.raw("GET", path, nil, &restored, 200)
	if restored.Progress != progress || restored.UpdatedAt.IsZero() {
		t.Fatal(restored)
	}
	var n events.Notification
	p.call("events/catch-up", events.CatchUpRequest{Kind: "catch_up"}, &n)
	if n.Delivery != events.DirectOnly || n.ThirdPartyPush || n.SignalingRelay || n.Seq != 1 {
		t.Fatal(n)
	}
	p.post("/v1/events/catch-up", "control", events.CatchUpRequest{Kind: "catch_up", SinceSeq: n.Seq}, nil, 204, nil)
	shareSource := p.stat()
	p.start(shareSource)
	stalled := p.stalled(shareSource)
	must(t, a.Call(t.Context(), "share/remove", admin.ID{ID: "movies"}, nil))
	frame, err := stalled.ReadFrame()
	must(t, err)
	if _, ok := frame.(*http2.RSTStreamFrame); !ok {
		t.Fatalf("share stream not reset: %T", frame)
	}
	awaitRelease(t, s, root)
	p.raw("GET", path, nil, nil, 403)
	p.raw("PUT", "playback/progress", progress, nil, 403)
	p.post("/v1/files/search", "control", map[string]any{"kind": "search", "target": target, "query": "movie"}, &files.Rejection{}, 403, nil)
	must(t, a.Call(t.Context(), "share/add", share, nil))
	p.raw("GET", path, nil, nil, 404)
	p.raw("PUT", "playback/progress", progress, nil, 204)
	src = p.stat()
	p.start(src)
	ch, err := signaling.DeriveChannel(secret, s.db.LocalID(), "phone", 60, time.Now().Unix()/60)
	must(t, err)
	_, err = s.channels.Resolve(ch.ChannelID)
	must(t, err)
	stream := p.stalled(src)
	started := time.Now()
	must(t, a.Call(t.Context(), "revoke", admin.ID{ID: "phone"}, nil))
	if frame, err = stream.ReadFrame(); err == nil || errors.Is(err, os.ErrDeadlineExceeded) || time.Since(started) > 2*time.Second {
		t.Fatalf("stream survived revoke %v %v", frame, err)
	}
	if _, err = s.channels.Resolve(ch.ChannelID); !errors.Is(err, signaling.ErrChannel) {
		t.Fatal("channel retained")
	}
	if _, err = s.db.Progress("phone", "movies", "movie.mp4"); err == nil {
		t.Fatal("history retained")
	}
	connect(t, s.businessListener, key, pin).reject()
	awaitRelease(t, s, root)
	var devices []store.Device
	must(t, a.Call(t.Context(), "devices", nil, &devices))
	if len(devices) != 1 || devices[0].Status != "revoked" || devices[0].RevokedAt == nil {
		t.Fatal(devices)
	}
}

func TestRevokedDeviceCannotReuseLiveHTTP2Connection(t *testing.T) {
	x := setupPhone(t, false)
	conn, err := tls.Dial("tcp", x.p.addr, x.p.tls)
	must(t, err)
	defer conn.Close()
	// Bind to this exact mTLS socket. A normal Transport may silently redial.
	cc, err := new(http2.Transport).NewClientConn(conn)
	must(t, err)
	defer cc.Close()
	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, "https://"+x.p.addr+"/v1/shares", nil)
	must(t, err)
	res, err := cc.RoundTrip(req)
	must(t, err)
	_, err = io.Copy(io.Discard, res.Body)
	must(t, err)
	must(t, res.Body.Close())
	if res.StatusCode != http.StatusOK || res.ProtoMajor != 2 || !cc.CanTakeNewRequest() {
		t.Fatal("expected live authenticated HTTP/2 connection")
	}
	must(t, x.a.Call(ctx, "revoke", admin.ID{ID: "phone"}, nil))
	res, err = cc.RoundTrip(req.Clone(ctx))
	if res != nil {
		res.Body.Close()
		t.Fatalf("revoked connection returned %s", res.Status)
	}
	if err == nil || ctx.Err() != nil {
		t.Fatal("expected immediate stream or socket rejection", err)
	}
}

func TestPanectlPairAndRevoke(t *testing.T) {
	cli := filepath.Join(t.TempDir(), "panectl.exe")
	build := exec.CommandContext(t.Context(), "go", "build", "-o", cli, "../../cmd/panectl")
	build.Env = append(os.Environ(), "GOPROXY=off")
	if out, err := build.CombinedOutput(); err != nil {
		t.Fatal(err, string(out))
	}
	s, a := launch(t, t.TempDir())
	key, err := crypto.NewIdentity()
	must(t, err)
	pin, secret := pairPhone(t, s, a, "script", key, cli)
	clear(secret)
	p := connect(t, s.businessListener, key, pin)
	p.raw("GET", "diagnostics", nil, nil, 200)
	cmd := exec.CommandContext(t.Context(), cli, "--data-dir", s.dir, "revoke", "script")
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatal(err, string(out))
	}
	connect(t, s.businessListener, key, pin).reject()
}
