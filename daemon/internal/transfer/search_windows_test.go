package transfer

import (
	"fmt"
	"os"
	"path/filepath"
	"testing"
	"time"

	"pane/daemon/internal/files"
)

func waitFor(t *testing.T, i *Index, query string, count int) {
	t.Helper()
	deadline := time.Now().Add(4 * time.Second)
	for {
		hits, err := i.Search(t.Context(), "phone", query)
		if err != nil {
			t.Fatal(err)
		}
		if len(hits) == count {
			return
		}
		if time.Now().After(deadline) {
			t.Fatalf("%q: got %d want %d", query, len(hits), count)
		}
		time.Sleep(10 * time.Millisecond)
	}
}
func TestLiveAndFTS5Watch(t *testing.T) {
	root, r := share(t)
	folder := filepath.Join(root, "sub")
	if err := os.Mkdir(folder, 0700); err != nil {
		t.Fatal(err)
	}
	p := filepath.Join(folder, "中文-Project_v2.txt")
	put(t, p, "a")
	for j := range 1024 {
		put(t, filepath.Join(root, fmt.Sprintf("file-%d", j)), "b")
	}
	now := time.Now()
	hits, err := Search(t.Context(), r, "phone", files.Path("docs", ""), "中文")
	if err != nil || len(hits) != 1 {
		t.Fatal(hits, err)
	}
	t.Logf("live search, 1026 entries: %s", time.Since(now))
	now = time.Now()
	i, err := OpenIndex(t.Context(), r, "phone", "docs")
	if err != nil {
		t.Fatal(err)
	}
	defer i.Close()
	t.Logf("initial FTS5 scan: %s", time.Since(now))
	now = time.Now()
	waitFor(t, i, "中文", 1)
	t.Logf("indexed search including reauthorization: %s", time.Since(now))
	for _, q := range []string{"文", "-pro", "jecT_v2", ".txt"} {
		waitFor(t, i, q, 1)
	}
	waitFor(t, i, "\" OR *", 0)
	renamed := filepath.Join(folder, "移动文档.txt")
	if err := os.Rename(p, renamed); err != nil {
		t.Fatal(err)
	}
	waitFor(t, i, "移动", 1)
	waitFor(t, i, "中文", 0)
	put(t, filepath.Join(folder, "增量.data"), "new")
	waitFor(t, i, "增量", 1)
	if err := os.Rename(folder, folder+"-renamed"); err != nil {
		t.Fatal(err)
	}
	waitFor(t, i, "sub-renamed", 1)
	waitFor(t, i, "移动", 1)
	if err := os.Remove(filepath.Join(folder+"-renamed", "移动文档.txt")); err != nil {
		t.Fatal(err)
	}
	waitFor(t, i, "移动", 0)
	if err := r.Remove("docs"); err != nil {
		t.Fatal(err)
	}
	if err := r.Add("docs", root, rights); err != nil {
		t.Fatal(err)
	}
	if hits, err := i.Search(t.Context(), "phone", "增量"); len(hits) > 0 || err == nil {
		t.Fatal("revoked index active")
	}
	select {
	case <-i.done:
	case <-time.After(2 * time.Second):
		t.Fatal("watch not closed")
	}
}

func TestSearchRechecksStaleHits(t *testing.T) {
	root, r := share(t)
	dir := filepath.Join(root, "inner")
	if err := os.Mkdir(dir, 0700); err != nil {
		t.Fatal(err)
	}
	p := filepath.Join(dir, "安全.txt")
	put(t, p, "file")
	outside := t.TempDir()
	put(t, filepath.Join(outside, "escaped.txt"), "private")
	if err := os.Symlink(outside, filepath.Join(root, "redirect")); err != nil {
		t.Fatal(err)
	}
	i, err := OpenIndex(t.Context(), r, "phone", "docs")
	if err != nil {
		t.Fatal(err)
	}
	defer i.Close()
	// Force a stale record even if the watcher already noticed the reparse point.
	if _, err := i.db.Exec("INSERT INTO paths(path,terms) VALUES(?,?)", "redirect/escaped.txt", terms("escaped.txt")); err != nil {
		t.Fatal(err)
	}
	waitFor(t, i, "escaped", 0)
	waitFor(t, i, "安全", 1)
	if err := os.Link(p, filepath.Join(t.TempDir(), "link")); err != nil {
		t.Fatal(err)
	}
	waitFor(t, i, "安全", 0)
	put(t, filepath.Join(dir, "overlap.txt"), "file")
	waitFor(t, i, "overlap", 1)
	if err := r.Add("stricter", dir, files.Permissions{}); err != nil {
		t.Fatal(err)
	}
	waitFor(t, i, "overlap", 0)
	if hits, err := Search(t.Context(), r, "phone", files.Path("docs", ""), "overlap"); err != nil || len(hits) != 0 {
		t.Fatal(hits, err)
	}
	if hits, err := i.Search(t.Context(), "stranger", "inner"); len(hits) != 0 || err == nil {
		t.Fatal("wrong device")
	}
}
func TestOverflowAndMissedEventsRescan(t *testing.T) {
	root, r := share(t)
	put(t, filepath.Join(root, "missed.txt"), "file")
	i, err := openIndex(t.Context(), r, "phone", "docs", 200*time.Millisecond)
	if err != nil {
		t.Fatal(err)
	}
	defer i.Close()
	for _, buf := range [][]byte{nil, {1, 2}, make([]byte, 12)} {
		if _, err := i.db.Exec("DELETE FROM paths"); err != nil {
			t.Fatal(err)
		}
		if err := i.refresh(changes(buf)); err != nil {
			t.Fatal(err)
		}
		waitFor(t, i, "missed", 1)
	}
	if _, err := i.db.Exec("DELETE FROM paths"); err != nil {
		t.Fatal(err)
	}
	waitFor(t, i, "missed", 1) // no OS notification, periodic recovery only
}
