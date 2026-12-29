package desktop

import (
	"bytes"
	"context"
	"crypto/tls"
	"encoding/json/v2"
	"errors"
	"io"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
	"unsafe"

	"golang.org/x/net/http2"
	"golang.org/x/sys/windows"
	"pane/daemon/internal/admin"
	"pane/daemon/internal/crypto"
	"pane/daemon/internal/files"
	"pane/daemon/internal/pairing"
	"pane/daemon/internal/scheduler"
	"pane/daemon/internal/transport/mtls"
)

func check(t *testing.T, err error) {
	t.Helper()
	if err != nil {
		t.Fatal(err)
	}
}
func loopback(dir string) Config {
	return Config{DataDir: dir, PairAddr: "127.0.0.1:0", MTLSAddr: "127.0.0.1:0", DisableMDNS: true, openRunKey: new(fakeRunKey).open}
}
func launch(t *testing.T, dir string) *Controller {
	t.Helper()
	c, err := Start(loopback(dir))
	check(t, err)
	t.Cleanup(func() { check(t, c.Close()) })
	return c
}

func TestControllerSharesAndRestart(t *testing.T) {
	dir, root := t.TempDir(), t.TempDir()
	c := launch(t, dir)
	status, err := c.Status()
	check(t, err)
	if !crypto.ValidDigest(status.Fingerprint) || status.ShortFingerprint != status.Fingerprint[:16] ||
		status.PowerLeases != 0 || status.MDNS || status.Netguard != "loopback" || status.Lifecycle.PCOnline != "daemon_running" || status.MTLSPort == 0 || status.PairPort == 0 {
		t.Fatal("incorrect startup status")
	}
	if dupe, err := Start(loopback(dir)); err == nil {
		dupe.Close()
		t.Fatal("shared operation ledger")
	}
	other, err := admin.Dial(dir)
	check(t, err)
	defer other.Close()
	var overview map[string]any
	check(t, other.Call(t.Context(), "status", nil, &overview))
	if _, ok := overview["sunshineRunning"].(bool); !ok || overview["activeAgentSessions"] != nil || overview["pendingApprovals"] != nil {
		t.Fatal("unexpected remote desktop or session fields in admin status")
	}
	perms := files.Permissions{Browse: true, Stat: true, Preview: true}
	for _, invalid := range []string{dir, filepath.Join(root, "missing"), ".", `\\server\share`} {
		if err = c.AddShare("bad", invalid, perms); !errors.Is(err, errRoot) {
			t.Fatal(err)
		}
	}
	if c.AddShare("bad/name", root, perms) != errInvalidID || c.AddShare("x", root, files.Permissions{Recycle: true}) != errPermissions {
		t.Fatal("invalid policy accepted")
	}
	check(t, c.AddShare("movies", root, perms))
	if c.AddShare("movies", root, perms) != errDuplicate {
		t.Fatal("duplicate accepted")
	}
	var list []admin.Share
	check(t, other.Call(t.Context(), "share/list", nil, &list))
	if len(list) != 1 || list[0].Permissions != perms || list[0].Path != root {
		t.Fatal("share unavailable via independent admin connection")
	}
	_, err = c.StartPairing(time.Minute, "")
	check(t, err)
	check(t, c.Close())
	check(t, c.Close())
	assertNoMediaChildren(t)
	if _, err = c.Status(); err != errAdmin {
		t.Fatal("closed controller accepted admin request")
	}
	if _, err = admin.Dial(dir); err == nil {
		t.Fatal("admin record still live")
	}
	for _, addr := range []string{status.LANHint, status.BusinessAddress} {
		l, err := net.Listen("tcp", addr)
		check(t, err)
		check(t, l.Close())
	}
	c = launch(t, dir)
	list, err = c.ListShares()
	check(t, err)
	if len(list) != 1 || list[0].ID != "movies" {
		t.Fatal("share not persisted")
	}
	check(t, c.RemoveShare("movies"))
	if c.RemoveShare("movies") == nil {
		t.Fatal("removed nonexistent share")
	}
	s, err := c.Status()
	check(t, err)
	if s.ActiveShares != 0 || s.Fingerprint != status.Fingerprint {
		t.Fatal("unexpected share count or identity rotation")
	}
	check(t, c.Close())
	check(t, os.Rename(root, root+"-released"))
	check(t, os.Rename(root+"-released", root))
}

func assertNoMediaChildren(t *testing.T) {
	t.Helper()
	snapshot, err := windows.CreateToolhelp32Snapshot(windows.TH32CS_SNAPPROCESS, 0)
	check(t, err)
	defer windows.CloseHandle(snapshot)
	var entry windows.ProcessEntry32
	entry.Size = uint32(unsafe.Sizeof(entry))
	for err = windows.Process32First(snapshot, &entry); err == nil; err = windows.Process32Next(snapshot, &entry) {
		name := strings.ToLower(windows.UTF16ToString(entry.ExeFile[:]))
		if entry.ParentProcessID == uint32(os.Getpid()) && (name == "ffmpeg.exe" || name == "ffprobe.exe") {
			t.Fatal("media child survived shutdown")
		}
	}
	if err != windows.ERROR_NO_MORE_FILES {
		t.Fatal(err)
	}
}

func eventually(t *testing.T, ready func() bool) {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for !ready() {
		if time.Now().After(deadline) {
			t.Fatal("timed out waiting for state transition")
		}
		time.Sleep(10 * time.Millisecond)
	}
}
func TestInviteLifetimeAndCancellation(t *testing.T) {
	c := launch(t, t.TempDir())
	if _, err := c.StartPairing(6*time.Minute, ""); err == nil {
		t.Fatal("long TTL accepted")
	}
	if _, err := c.StartPairing(time.Minute, "example.org:443"); err != errHint {
		t.Fatal("non-LAN hint")
	}
	for range 17 { // cancellation returns the limited approval slot
		i, err := c.StartPairing(time.Minute, "[fd00::1]:44772")
		check(t, err)
		if i.LANHint != "[fd00::1]:44772" || c.PairingState().State != "waiting_scan" {
			t.Fatal("wrong hint or state")
		}
		check(t, c.CancelPairing())
	}
	if c.PairingState().State != "idle" {
		t.Fatal("cancel left pending state")
	}
	_, err := c.StartPairing(300*time.Millisecond, "")
	check(t, err)
	eventually(t, func() bool { return c.PairingState().State == "expired" })
	if c.DecidePairing(true) == nil {
		t.Fatal("expired approval")
	}
}

func pairRequest(t *testing.T, ctx context.Context, addr, action string, payload any) *http.Request {
	t.Helper()
	data, err := json.Marshal(payload)
	check(t, err)
	wire, err := scheduler.Encode(scheduler.Message{Version: 1, Lane: scheduler.Control, RequestID: crypto.Nonce(), MessageID: crypto.Nonce(), Payload: data})
	check(t, err)
	req, err := http.NewRequestWithContext(ctx, "POST", "https://"+addr+"/pair/"+action, bytes.NewReader(wire))
	check(t, err)
	return req
}
func readMessage(t *testing.T, res *http.Response, out any) {
	t.Helper()
	defer res.Body.Close()
	if res.StatusCode != 200 || res.ProtoMajor != 2 {
		t.Fatal(res.Status)
	}
	data, err := io.ReadAll(res.Body)
	check(t, err)
	msg, err := scheduler.Decode(data)
	check(t, err)
	check(t, json.Unmarshal(msg.Payload, out))
}

func TestSignedPairingAndLiveRevocation(t *testing.T) {
	c := launch(t, t.TempDir())
	key, err := crypto.NewIdentity()
	check(t, err)
	const id = "phone_test"
	s, err := c.Status()
	check(t, err)
	cfg, err := mtls.ClientTLSConfig(key, s.Fingerprint)
	check(t, err)
	client := &http.Client{Transport: &http.Transport{TLSClientConfig: cfg, ForceAttemptHTTP2: true}, Timeout: 15 * time.Second}
	defer client.CloseIdleConnections()
	var previous string
	for _, decision := range []string{"reject", "disconnect", "cancel", "approve"} {
		i, err := c.StartPairing(time.Minute, "")
		check(t, err)
		raw, err := crypto.Decode(strings.TrimPrefix(i.InviteURI, "pane://pair?invite="))
		check(t, err)
		invite, err := crypto.DecodeWire[pairing.Invite](raw)
		check(t, err)
		if len(invite.LANHints) != 1 || invite.LANHints[0] != s.LANHint || i.LANHint != s.LANHint || !invite.SingleUse || !strings.Contains(i.QRSVG, "crispEdges") {
			t.Fatal("invalid QR")
		}
		if c.DecidePairing(true) == nil {
			t.Fatal("approved before challenge")
		}
		phone, err := pairing.NewPhone(id, key, invite, time.Now())
		check(t, err)
		req := pairRequest(t, t.Context(), i.LANHint, "challenge", invite)
		req.Header.Set("Pane-Phone-Id", id)
		req.Header.Set("Pane-Phone-Nonce", phone.Nonce())
		res, err := client.Do(req)
		check(t, err)
		var challenge pairing.Challenge
		readMessage(t, res, &challenge)
		proof, comparison, err := phone.Respond(challenge, res.Header.Get("Pane-Host-Signature"), time.Now())
		check(t, err)
		ctx, cancel := context.WithCancel(t.Context())
		defer cancel()
		req = pairRequest(t, ctx, i.LANHint, "response", proof)
		done := make(chan struct{})
		var response *http.Response
		var postErr error
		go func() { response, postErr = client.Do(req); close(done) }()
		eventually(t, func() bool { return c.PairingState().State == "confirm_sas" })
		display := c.PairingState()
		if display.SAS != comparison.SAS || len(display.SAS) != 6 || display.PhoneDeviceID != id || display.TranscriptDigest != comparison.TranscriptDigest {
			t.Fatal("SAS mismatch")
		}
		devices, err := c.ListDevices()
		check(t, err)
		if len(devices) != 0 || c.decide(true, previous) != errStale {
			t.Fatal("approved without a current user decision")
		}
		previous = display.TranscriptDigest
		switch decision {
		case "disconnect":
			cancel()
		case "cancel":
			check(t, c.CancelPairing())
		default:
			check(t, c.DecidePairing(decision == "approve"))
		}
		<-done
		if decision == "disconnect" {
			if postErr == nil {
				response.Body.Close()
				t.Fatal("disconnected phone accepted")
			}
			eventually(t, func() bool { return c.PairingState().State == "error" })
			continue
		}
		check(t, postErr)
		if decision != "approve" {
			response.Body.Close()
			if response.StatusCode != 403 || decision == "reject" && c.PairingState().State != "rejected" {
				t.Fatal("failed rejection")
			}
			continue
		}
		var confirm pairing.Confirmation
		readMessage(t, response, &confirm)
		_, err = phone.Finish(confirm, time.Now())
		check(t, err)
		if c.PairingState().State != "succeeded" || c.DecidePairing(true) == nil {
			t.Fatal("decision reused")
		}
	}
	devices, err := c.ListDevices()
	check(t, err)
	if len(devices) != 1 || devices[0].Fingerprint != key.Fingerprint() || devices[0].Status != "active" {
		t.Fatal("pairing not visible")
	}
	conn, err := tls.DialWithDialer(&net.Dialer{Timeout: 5 * time.Second}, "tcp", s.BusinessAddress, cfg)
	check(t, err)
	defer conn.Close()
	cc, err := new(http2.Transport).NewClientConn(conn)
	check(t, err)
	defer cc.Close()
	req, err := http.NewRequestWithContext(t.Context(), "GET", "https://"+s.BusinessAddress+"/v1/shares", nil)
	check(t, err)
	res, err := cc.RoundTrip(req)
	check(t, err)
	_, err = io.Copy(io.Discard, res.Body)
	check(t, err)
	res.Body.Close()
	if res.StatusCode != 200 || cc.State().Closed {
		t.Fatal("no live paired connection")
	}
	current, err := c.Status()
	check(t, err)
	if current.ActiveConnections != 1 || current.PairedDevices != 1 {
		t.Fatal("missing live session")
	}
	check(t, c.RevokeDevice(id))
	eventually(t, func() bool { return cc.State().Closed })
	current, err = c.Status()
	check(t, err)
	if current.ActiveConnections != 0 || current.PairedDevices != 0 {
		t.Fatal("session survived revocation")
	}
	if res, err := client.Do(req); err == nil {
		res.Body.Close()
		t.Fatal("revoked device reconnected")
	}
	devices, err = c.ListDevices()
	check(t, err)
	if len(devices) != 1 || devices[0].Status != "revoked" || devices[0].RevokedAt == nil {
		t.Fatal("missing revocation")
	}
}
