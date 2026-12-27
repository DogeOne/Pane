package media

import (
	"bytes"
	"context"
	"errors"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"pane/daemon/internal/crypto"
	"pane/daemon/internal/files"
	"pane/daemon/internal/scheduler"
)

func small(t *testing.T, dir string) string {
	must(t, os.WriteFile(filepath.Join(dir, "bytes"), []byte("0123456789"), 0600))
	return "bytes"
}

func TestOriginal(t *testing.T) {
	b := newBench(t, small, Config{})
	for _, tc := range []struct {
		req    any
		want   string
		offset int64
	}{
		{OriginalRange{"original_range", b.src, 4, 3}, "456", 4},
		{OriginalRange{"original_range", b.src, 8, crypto.MaxSafeInteger}, "89", 8},
		{TailRead{"tail_read", b.src, 4}, "6789", 6},
		{TailRead{"tail_read", b.src, 99}, "0123456789", 0},
	} {
		got := call[OriginalBytes](t, b.Peer, tc.req)
		if got.Offset != tc.offset || got.Source != b.src || string(decode(t, got.Data)) != tc.want {
			t.Fatal(got)
		}
	}
	req := OriginalRange{"original_range", b.src, 0, 8}
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	if _, err := b.Handle(ctx, "player", message(t, "cancelled", req)); !errors.Is(err, context.Canceled) {
		t.Fatal(err)
	}
	// Hold the pin acquisition until cancel has been accepted on the
	// control lane. A new range on the same grant must still succeed.
	pending := message(t, "pending", req)
	abandon := message(t, "cancel", Cancel{"cancel", "pending"})
	done := make(chan error, 1)
	func() {
		b.engine.pinsMu.Lock()
		defer b.engine.pinsMu.Unlock()
		go func() {
			_, err := b.Handle(t.Context(), "player", pending)
			done <- err
		}()
		waitUntil(t, func() bool {
			b.mu.Lock()
			defer b.mu.Unlock()
			return b.calls["pending"] != nil
		})
		resp, err := b.Handle(t.Context(), "player", abandon)
		if resp != nil || err != nil {
			t.Fatal("cancel was not one-way")
		}
	}()
	if !errors.Is(<-done, context.Canceled) {
		t.Fatal("cancel did not suppress stale response")
	}
	call[OriginalBytes](t, b.Peer, req)
	if f, err := os.OpenFile(filepath.Join(b.root, "bytes"), os.O_WRONLY, 0); err == nil {
		f.Close()
		t.Fatal("writer acquired pinned file")
	}
	req.Version.Size++
	if got := call[Abort](t, b.Peer, req); got != abort(b.src.FileID) {
		t.Fatal(got)
	}
	waitAbort(t, b)
	if got := call[Abort](t, b.Peer, TailRead{"tail_read", b.src, 1}); got.Code != files.VersionMismatch {
		t.Fatal(got)
	}
}

func TestPausedVersionChange(t *testing.T) {
	b := newBench(t, small, Config{})
	call[OriginalBytes](t, b.Peer, TailRead{"tail_read", b.src, 1})
	stamp := time.Unix(1700000000, 0)
	must(t, os.Chtimes(filepath.Join(b.root, "bytes"), stamp, stamp))
	waitAbort(t, b)
	call[Abort](t, b.Peer, TailRead{"tail_read", b.src, 1})
}

func waitAbort(t *testing.T, b *bench) {
	t.Helper()
	select {
	case got := <-b.Aborts():
		if got != abort(b.src.FileID) {
			t.Fatal(got)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("missing asynchronous abort")
	}
}

func TestChangedAndRemoved(t *testing.T) {
	b := newBench(t, small, Config{})
	must(t, os.WriteFile(filepath.Join(b.root, "bytes"), []byte("different"), 0600))
	call[Abort](t, b.Peer, OriginalRange{"original_range", b.src, 0, 2})
	entry, err := b.engine.registry.Stat("phone", files.Path("share", "bytes"))
	must(t, err)
	b.src = Source{entry.FileID, entry.Version}
	other := b.engine.Connect(t.Context(), "other", Client{})
	defer other.Close()
	req := TailRead{"tail_read", b.src, 2}
	call[Abort](t, other, req)
	call[OriginalBytes](t, b.Peer, req)
	must(t, b.engine.registry.Remove("share"))
	waitAbort(t, b)
	call[Abort](t, b.Peer, req)
}

func TestStrictWire(t *testing.T) {
	b := newBench(t, small, Config{})
	good := message(t, "read", OriginalRange{"original_range", b.src, 1, 3})
	for _, payload := range []string{
		strings.Replace(string(good.Payload), `"offset":"1"`, `"offset":"01"`, 1),
		strings.Replace(string(good.Payload), `"offset":"1"`, `"offset":"18446744073709551615"`, 1),
		strings.Replace(string(good.Payload), `"length":3`, `"length":3,"length":2`, 1),
		strings.Replace(string(good.Payload), `"length":3`, `"length":0`, 1),
		strings.Replace(string(good.Payload), `"length":3`, `"length":3,"path":"secret"`, 1),
		`{"kind":"tail_read"}`,
		string(message(t, "reply", abort(b.src.FileID)).Payload),
	} {
		m := good
		m.Payload = []byte(payload)
		if _, err := b.Handle(t.Context(), "player", m); !errors.Is(err, crypto.ErrWire) {
			t.Fatalf("bad payload accepted (%v)", err)
		}
	}
	good.Lane = scheduler.Control
	if _, err := b.Handle(t.Context(), "player", good); !errors.Is(err, crypto.ErrWire) {
		t.Fatal("wrong lane")
	}
	req := request(b.src, 0)
	req.Delivery = HLS()
	*req.Delivery.Prepopulate = true
	if _, err := b.Handle(t.Context(), "player", message(t, "virtual", req)); !errors.Is(err, crypto.ErrWire) {
		t.Fatal("accepted virtual HLS")
	}
}

func TestFeeder(t *testing.T) {
	b := newBench(t, small, Config{})
	src, err := b.pin(t.Context(), b.src)
	must(t, err)
	defer b.unpin(src, false)
	if src.reader.ExternalReopen() != files.ExternalReopenUnsafe {
		t.Fatal("unsafe path reopen")
	}
	first, err := newFeeder(t.Context(), src.reader)
	must(t, err)
	defer first.close()
	second, err := newFeeder(t.Context(), src.reader)
	must(t, err)
	defer second.close()
	if !strings.HasPrefix(first.address, "127.0.0.1:") || first.address == second.address {
		t.Fatal("not independent IPv4 loopback")
	}
	foreign := strings.Replace(second.url, second.address, first.address, 1)
	client := http.Client{Transport: &http.Transport{DisableKeepAlives: true}, Timeout: 3 * time.Second}
	for _, tc := range []struct {
		method, url, header string
		status              int
		want                string
	}{
		{"HEAD", first.url, "", 200, ""},
		{"GET", first.url, "bytes=4-6", 206, "456"},
		{"GET", first.url, "bytes=9-", 206, "9"},
		{"GET", first.url, "bytes=-4", 206, "6789"},
		{"GET", first.url, "bytes=10-", 416, ""},
		{"GET", foreign, "", 404, ""},
		{"POST", first.url, "", 404, ""},
	} {
		req, err := http.NewRequest(tc.method, tc.url, nil)
		must(t, err)
		if tc.header != "" {
			req.Header.Set("Range", tc.header)
		}
		resp, err := client.Do(req)
		must(t, err)
		data, err := io.ReadAll(resp.Body)
		resp.Body.Close()
		must(t, err)
		if resp.StatusCode != tc.status || tc.status < 300 && (!bytes.Equal(data, []byte(tc.want)) || resp.Header.Get("Accept-Ranges") != "bytes") {
			t.Fatalf("unexpected %s %s response %d", tc.method, tc.header, resp.StatusCode)
		}
		if tc.method == "HEAD" && resp.ContentLength != 10 {
			t.Fatal(resp.ContentLength)
		}
	}
}

func TestRejectPlaylistInput(t *testing.T) {
	b := newBench(t, func(t *testing.T, dir string) string {
		must(t, os.WriteFile(filepath.Join(dir, "list"), []byte("ffconcat version 1.0\nfile other.mp4\n"), 0600))
		return "list"
	}, Config{})
	if _, err := b.Inspect(t.Context(), b.src); !errors.Is(err, ErrTool) {
		t.Fatal(err)
	}
}
