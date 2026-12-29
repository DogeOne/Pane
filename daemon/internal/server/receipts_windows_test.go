package server

import (
	"bytes"
	"database/sql"
	"errors"
	"os"
	"path/filepath"
	"testing"
	"time"

	"pane/daemon/internal/admin"
	"pane/daemon/internal/crypto"
	"pane/daemon/internal/files"
	"pane/daemon/internal/idempotency"
	"pane/daemon/internal/transfer"
)

func (x *fixture) reconnect(t *testing.T, restart bool) {
	t.Helper()
	x.p.http.CloseIdleConnections()
	if restart {
		x.a.Close()
		must(t, x.s.Close())
		x.s, x.a = launch(t, x.s.dir)
	}
	x.p = connect(t, x.s.businessListener, x.key, x.pin)
}

func (x *fixture) checkReceipt(t *testing.T, path string, req any, b idempotency.Binding) {
	t.Helper()
	var r idempotency.Record
	x.p.call(path, req, &r)
	if r.State != idempotency.Succeeded || r.Binding != b {
		t.Fatal(r)
	}
}

func (x *fixture) denyRemovedShare(t *testing.T, path string, req any) {
	t.Helper()
	must(t, x.a.Call(t.Context(), "share/remove", admin.ID{ID: x.share.ID}, nil))
	x.p.post("/v1/"+path, "control", req, &files.Rejection{}, 403, nil)
	// Recreating the same name, path and permissions is a new host grant.
	must(t, x.a.Call(t.Context(), "share/add", x.share, nil))
	x.p.post("/v1/"+path, "control", req, &files.Rejection{}, 403, nil)
}

func TestUploadStatusReadOnly(t *testing.T) {
	x := setupPhone(t, false)
	const route = "files/upload/status"
	data := []byte("receipt")
	commit := beginUpload(t, x.p, data)
	uploadBytes(t, x.p, commit.UploadID, 0, data)
	q := transfer.StatusQuery{IdempotencyKey: commit.Binding.IdempotencyKey, PayloadDigest: commit.Binding.PayloadDigest, TTLSeconds: 3600}
	status := func() transfer.CommitStatus {
		t.Helper()
		var got transfer.CommitStatus
		x.p.raw("POST", route, q, &got, 200)
		return got
	}
	x.p.raw("GET", route, nil, nil, 405)
	x.p.raw("POST", route, map[string]any{"idempotencyKey": q.IdempotencyKey, "payloadDigest": q.PayloadDigest, "ttlSeconds": 3600, "deviceId": "phone"}, nil, 400)
	bad := q
	bad.TTLSeconds = 0
	x.p.raw("POST", route, bad, nil, 400)
	bad = q
	bad.PayloadDigest = "bad"
	x.p.raw("POST", route, bad, nil, 400)
	if got := status(); got != (transfer.CommitStatus{State: "unknown"}) {
		t.Fatal(got)
	}
	if _, err := x.s.ledger.Lookup(t.Context(), "phone", commit.Binding.Lookup()); !errors.Is(err, sql.ErrNoRows) {
		t.Fatal("status reserved key", err)
	}
	if _, err := os.Stat(filepath.Join(x.share.Path, "staged.bin")); !os.IsNotExist(err) {
		t.Fatal("status published a file", err)
	}

	// Discard the response and lose the connection (and upload session).
	x.p.post("/v1/files/upload/commit", "control", commit, nil, 200, nil)
	x.reconnect(t, true)
	got := status()
	if got.State != idempotency.Succeeded || got.RelativePath != "staged.bin" || got.FileID != x.p.statFile("staged.bin").Version.FileID {
		t.Fatal(got)
	}
	if retry := status(); retry != got {
		t.Fatal(retry)
	}
	if _, err := os.Stat(filepath.Join(x.share.Path, "staged (1).bin")); !os.IsNotExist(err) {
		t.Fatal("status duplicated the upload", err)
	}
	bad = q
	bad.PayloadDigest = crypto.SHA256(nil)
	var failure map[string]string
	x.p.raw("POST", route, bad, &failure, 409)
	if len(failure) != 1 || failure["code"] != "idempotency_conflict" {
		t.Fatal(failure)
	}

	// A genuine second upload collides. The receipt must retain its actual
	// published name even across a restart and a later rename on the PC.
	second := beginUpload(t, x.p, data)
	uploadBytes(t, x.p, second.UploadID, 0, data)
	x.p.call("files/upload/commit", second, nil)
	q.IdempotencyKey = second.Binding.IdempotencyKey
	q.PayloadDigest = second.Binding.PayloadDigest
	x.reconnect(t, true)
	other := status()
	if other.RelativePath != "staged (1).bin" || other.FileID == got.FileID || other.State != idempotency.Succeeded {
		t.Fatal(other)
	}
	must(t, os.Rename(filepath.Join(x.share.Path, other.RelativePath), filepath.Join(x.share.Path, "moved")))
	if got := status(); got != other {
		t.Fatal("status followed a new path", got)
	}
	key, err := crypto.NewIdentity()
	must(t, err)
	pin, secret := pairPhone(t, x.s, x.a, "tablet", key, "")
	clear(secret)
	tablet := connect(t, x.s.businessListener, key, pin)
	var hidden transfer.CommitStatus
	tablet.raw("POST", route, q, &hidden, 200)
	if hidden != (transfer.CommitStatus{State: "unknown"}) {
		t.Fatal(hidden)
	}
	must(t, x.a.Call(t.Context(), "share/remove", admin.ID{ID: x.share.ID}, nil))
	x.p.raw("POST", route, q, &files.Rejection{}, 403)
	must(t, x.a.Call(t.Context(), "share/add", x.share, nil))
	x.p.raw("POST", route, q, &files.Rejection{}, 403)
}

func TestUploadReceiptAcrossReconnectAndRestart(t *testing.T) {
	x := setupPhone(t, false)
	const path = "files/upload/commit"
	data := []byte("unique")
	req := beginUpload(t, x.p, data)
	uploadBytes(t, x.p, req.UploadID, 0, data)
	x.checkReceipt(t, path, req, req.Binding)
	x.checkReceipt(t, path, req, req.Binding)
	x.reconnect(t, false)
	x.checkReceipt(t, path, req, req.Binding)
	x.reconnect(t, true)
	x.checkReceipt(t, path, req, req.Binding)
	for _, tc := range []struct {
		code   string
		change func(*transfer.Commit)
	}{
		{"idempotency_conflict", func(c *transfer.Commit) { c.Binding.PayloadDigest = crypto.SHA256(nil) }},
		{"idempotency_conflict", func(c *transfer.Commit) { c.UploadID = crypto.Nonce() }},
		{"expired", func(c *transfer.Commit) {
			c.Binding.IssuedAt = time.Now().Add(-time.Hour).UTC().Format(time.RFC3339Nano)
		}},
		{"device_mismatch", func(c *transfer.Commit) { c.Binding.DeviceID = "tablet" }},
	} {
		bad := req
		tc.change(&bad)
		var r idempotency.Rejection
		x.p.post("/v1/"+path, "control", bad, &r, 409, nil)
		if r.Code != tc.code {
			t.Fatal(r)
		}
	}
	wrong := req
	wrong.SHA256 = crypto.SHA256(nil)
	x.p.post("/v1/"+path, "control", wrong, &files.Rejection{}, 403, nil)
	key, err := crypto.NewIdentity()
	must(t, err)
	pin, secret := pairPhone(t, x.s, x.a, "tablet", key, "")
	clear(secret)
	other := connect(t, x.s.businessListener, key, pin)
	other.post("/v1/"+path, "control", req, &idempotency.Rejection{}, 409, nil)
	wrong = req
	wrong.Binding.DeviceID = "tablet"
	other.post("/v1/"+path, "control", wrong, &files.Rejection{}, 403, nil)
	x.denyRemovedShare(t, path, req)
	all, err := os.ReadDir(x.share.Path)
	must(t, err)
	got, err := os.ReadFile(filepath.Join(x.share.Path, "staged.bin"))
	must(t, err)
	if len(all) != 2 || !bytes.Equal(got, data) {
		t.Fatal("duplicate or corrupt upload", all)
	}
}

func TestOpaqueRenameReceiptAcrossReconnect(t *testing.T) {
	x := setupPhone(t, false)
	const path = "files/organize"
	source := map[string]string{"fileId": x.p.stat().FileID}
	dest := transfer.SharePath{ShareID: "movies", RelativePath: "renamed.mp4"}
	body := idempotency.Body{Target: dest, Arguments: map[string]any{"source": source}}
	b := binding(t, "rename", body)
	req := map[string]any{"kind": "organize", "destination": dest, "source": source, "binding": b}
	x.checkReceipt(t, path, req, b)
	x.checkReceipt(t, path, req, b)
	// A new reservation must still require the original live handle and version.
	req["binding"] = binding(t, "rename", body)
	x.p.post("/v1/"+path, "control", req, &files.Rejection{}, 403, nil)
	req["binding"] = b
	x.reconnect(t, false)
	x.checkReceipt(t, path, req, b)
	x.reconnect(t, true)
	x.checkReceipt(t, path, req, b)
	req["source"] = map[string]string{"fileId": crypto.Nonce()}
	var conflict idempotency.Rejection
	x.p.post("/v1/"+path, "control", req, &conflict, 409, nil)
	if conflict.Code != "idempotency_conflict" {
		t.Fatal(conflict)
	}
	req["source"] = source
	expired := b
	expired.IssuedAt = time.Now().Add(-time.Hour).UTC().Format(time.RFC3339Nano)
	req["binding"] = expired
	x.p.post("/v1/"+path, "control", req, &conflict, 409, nil)
	if conflict.Code != "expired" {
		t.Fatal(conflict)
	}
	req["binding"] = b
	must(t, x.a.Call(t.Context(), "share/add", admin.Share{ID: "deny", Path: x.share.Path}, nil))
	x.p.post("/v1/"+path, "control", req, &files.Rejection{}, 403, nil)
	must(t, x.a.Call(t.Context(), "share/remove", admin.ID{ID: "deny"}, nil))
	x.checkReceipt(t, path, req, b)
	x.denyRemovedShare(t, path, req)
	got, err := os.ReadFile(filepath.Join(x.share.Path, dest.RelativePath))
	must(t, err)
	if !bytes.Equal(got, x.data) {
		t.Fatal("rename content changed")
	}
	if _, err = os.Stat(filepath.Join(x.share.Path, "movie.mp4")); !os.IsNotExist(err) {
		t.Fatal("original name still present", err)
	}
}
