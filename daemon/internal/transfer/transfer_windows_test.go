package transfer

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"testing"
	"time"

	"pane/daemon/internal/crypto"
	"pane/daemon/internal/files"
	"pane/daemon/internal/idempotency"
)

var rights = files.Permissions{Search: true, Browse: true, Stat: true, Upload: true, Download: true}

func share(t *testing.T) (string, *files.Registry) {
	t.Helper()
	root := t.TempDir()
	r := files.NewRegistry()
	t.Cleanup(func() { r.Close() })
	if err := r.Add("docs", root, rights); err != nil {
		t.Fatal(err)
	}
	return root, r
}
func put(t *testing.T, p, s string) {
	t.Helper()
	if err := os.WriteFile(p, []byte(s), 0600); err != nil {
		t.Fatal(err)
	}
}
func content(t *testing.T, p, want string) {
	t.Helper()
	data, err := os.ReadFile(p)
	if err != nil || string(data) != want {
		t.Fatal(string(data), err)
	}
}
func setup(t *testing.T, r *files.Registry, collision, data string) (*Session, *idempotency.Ledger, Commit) {
	t.Helper()
	l, err := idempotency.Open(filepath.Join(t.TempDir(), "log.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { l.Close() })
	spec := Upload{"upload", SharePath{"docs", "a.txt"}, int64(len(data)), crypto.SHA256([]byte(data)), collision}
	s, ready, err := Start(r, "phone", spec)
	if err != nil || ready.Kind != "upload_ready" || ready.VerifiedBytes != 0 {
		t.Fatal(ready, err)
	}
	t.Cleanup(func() { s.Close() })
	digest, err := CommitBody(spec, ready.UploadID).Digest("upload_commit")
	if err != nil {
		t.Fatal(err)
	}
	return s, l, Commit{"upload_commit", ready.UploadID, spec.SHA256, idempotency.Binding{
		DeviceID: "phone", IdempotencyKey: "k", IssuedAt: time.Now().UTC().Format(time.RFC3339Nano), TTLSeconds: 60,
		OpType: "upload_commit", PayloadDigest: digest}}
}
func chunk(id string, offset int64, data string) UploadChunk {
	return UploadChunk{"upload_chunk", id, offset, crypto.Encode([]byte(data)), crypto.SHA256([]byte(data))}
}
func TestResumablePrivateUploadKeepBoth(t *testing.T) {
	root, r := share(t)
	put(t, filepath.Join(root, "a.txt"), "old")
	s, l, c := setup(t, r, "", "abcdef")
	x := chunk(c.UploadID, 0, "abc")
	bad := x
	bad.SHA256 = c.SHA256
	if _, err := s.Write("phone", bad); err != files.DigestMismatch {
		t.Fatal(err)
	}
	if _, err := s.Write("other", x); err != files.AccessDenied {
		t.Fatal(err)
	}
	if _, err := s.Write("phone", x); err != nil {
		t.Fatal(err)
	}
	if _, err := s.Write("phone", x); err != files.DigestMismatch {
		t.Fatal(err)
	}
	if _, err := s.Write("phone", chunk(s.id, 4, "ef")); err != files.DigestMismatch {
		t.Fatal(err)
	}
	entries, err := r.Browse(t.Context(), "phone", files.Path("docs", ""))
	if err != nil || len(entries) != 1 {
		t.Fatal(entries, err)
	}
	resume, err := s.Resume(t.Context(), "phone", c.UploadID)
	if err != nil || resume.VerifiedBytes != 3 {
		t.Fatal(resume, err)
	}
	if _, err := s.Write("phone", chunk(s.id, 3, "def")); err != nil {
		t.Fatal(err)
	}
	for range 2 {
		rec, err := s.Commit(t.Context(), l, "phone", c, nil)
		if err != nil || rec.State != idempotency.Succeeded || s.PublishedName() != "a (1).txt" {
			t.Fatal(rec, err)
		}
	}
	content(t, filepath.Join(root, "a.txt"), "old")
	content(t, filepath.Join(root, "a (1).txt"), "abcdef")
	all, err := os.ReadDir(root)
	if err != nil || len(all) != 2 {
		t.Fatal(all, err)
	}
	if r.Remove("docs") != nil {
		t.Fatal("share removal")
	}
	if _, err := s.Commit(t.Context(), l, "phone", c, nil); err != files.AccessDenied {
		t.Fatal("receipt after revocation", err)
	}
}
func TestConfirmedOverwrite(t *testing.T) {
	root, r := share(t)
	p := filepath.Join(root, "a.txt")
	put(t, p, "old")
	s, l, c := setup(t, r, "confirmed_overwrite", "new")
	if _, err := s.Write("phone", chunk(s.id, 0, "new")); err != nil {
		t.Fatal(err)
	}
	if _, err := s.Commit(t.Context(), l, "phone", c, nil); err != files.AccessDenied && !errors.Is(err, files.AccessDenied) {
		t.Fatal(err)
	}
	content(t, p, "old")
	c.Binding.IdempotencyKey = "confirmed"
	rec, err := s.Commit(t.Context(), l, "phone", c, func(_ context.Context, d SharePath, v files.FileVersion) bool {
		return v.Size == 3 && d.RelativePath == "a.txt"
	})
	if err != nil || rec.State != idempotency.Succeeded {
		t.Fatal(rec, err)
	}
	content(t, p, "new")
}
func TestOverwriteRollbackDuringConfirmation(t *testing.T) {
	for _, revoke := range []bool{false, true} {
		root, r := share(t)
		p := filepath.Join(root, "a.txt")
		put(t, p, "original bytes")
		s, l, c := setup(t, r, "confirmed_overwrite", "short")
		if _, err := s.Write("phone", chunk(s.id, 0, "short")); err != nil {
			t.Fatal(err)
		}
		asked := false
		rec, err := s.Commit(t.Context(), l, "phone", c, func(context.Context, SharePath, files.FileVersion) bool {
			asked = true
			if revoke {
				if err := r.Remove("docs"); err != nil {
					t.Fatal(err)
				}
			}
			return revoke
		})
		if !asked || rec.State != idempotency.Failed || err == nil {
			t.Fatal(asked, rec, err)
		}
		content(t, p, "original bytes")
	}
}

func TestEmptyUpload(t *testing.T) {
	root, r := share(t)
	s, l, c := setup(t, r, "", "")
	rec, err := s.Commit(t.Context(), l, "phone", c, nil)
	if err != nil || rec.State != idempotency.Succeeded {
		t.Fatal(rec, err)
	}
	content(t, filepath.Join(root, "a.txt"), "")
}

func TestUploadRevocationAndIntegrity(t *testing.T) {
	for _, mode := range []string{"remove_readd", "incomplete", "wrong_whole", "changed_destination", "unverified_prefix", "forged_binding"} {
		t.Run(mode, func(t *testing.T) {
			root, r := share(t)
			p := filepath.Join(root, "a.txt")
			collision := "keep_both"
			if mode == "changed_destination" {
				put(t, p, "old")
				collision = "confirmed_overwrite"
			}
			s, l, c := setup(t, r, collision, "new")
			data := "new"
			if mode == "wrong_whole" {
				data = "bad"
			}
			if mode == "incomplete" {
				data = "ne"
			}
			if _, err := s.Write("phone", chunk(s.id, 0, data)); err != nil {
				t.Fatal(err)
			}
			switch mode {
			case "remove_readd":
				if r.Remove("docs") != nil || r.Add("docs", root, rights) != nil {
					t.Fatal("re-add")
				}
				if _, err := s.Resume(t.Context(), "phone", s.id); err == nil {
					t.Fatal("resumed")
				}
			case "changed_destination":
				put(t, p, "replacement")
			case "forged_binding":
				c.Binding.PayloadDigest = c.SHA256
			case "unverified_prefix":
				if err := s.stage.Append([]byte("extra"), 3); err != nil {
					t.Fatal(err)
				}
				if _, err := s.Resume(t.Context(), "phone", s.id); err != files.DigestMismatch {
					t.Fatal(err)
				}
			}
			if _, err := s.Commit(t.Context(), l, "phone", c, func(context.Context, SharePath, files.FileVersion) bool { return true }); err == nil {
				t.Fatal("committed")
			}
			if err := s.Close(); err != nil {
				t.Fatal(err)
			}
			if mode == "changed_destination" {
				content(t, p, "replacement")
				return
			}
			if all, err := os.ReadDir(root); err != nil || len(all) > 0 {
				t.Fatal(all, err)
			}
		})
	}
}

func TestDownloadRangesResumeAndWholeFile(t *testing.T) {
	root, r := share(t)
	p := filepath.Join(root, "a.txt")
	for _, data := range []string{"abcdef", ""} {
		put(t, p, data)
		e, err := r.Stat("phone", files.Path("docs", "a.txt"))
		if err != nil {
			t.Fatal(err)
		}
		if data != "" {
			for _, off := range []int64{4, 0, 2} {
				want := []byte(data[off : off+2])
				d := Download{"download", e.FileID, e.Version, off, 2}
				c, err := d.Read(t.Context(), r, "phone")
				if err != nil || c.Kind != "download_chunk" || c.Data != crypto.Encode(want) || c.SHA256 != crypto.SHA256(want) || c.Version != e.Version {
					t.Fatal(c, err)
				}
			}
			if err := os.WriteFile(p, []byte("blocked"), 0600); err == nil {
				t.Fatal("writer not excluded")
			}
		}
		done, err := (FinishDownload{"finish_download", e.FileID, e.Version}).Finish(t.Context(), r, "phone")
		if err != nil || done.Kind != "download_complete" || done.WholeFileSHA256 != crypto.SHA256([]byte(data)) {
			t.Fatal(done, err)
		}
	}
}

func TestDownloadMutationAndRevocation(t *testing.T) {
	for _, mode := range []string{"replace", "wrong_version", "remove", "overlap", "mtime"} {
		t.Run(mode, func(t *testing.T) {
			root, r := share(t)
			p := filepath.Join(root, "a.txt")
			put(t, p, "abcdef")
			e, err := r.Stat("phone", files.Path("docs", "a.txt"))
			if err != nil {
				t.Fatal(err)
			}
			d := Download{"download", e.FileID, e.Version, 0, 3}
			if mode == "replace" {
				if err = os.Rename(p, p+".old"); err != nil {
					t.Fatal(err)
				}
				put(t, p, "abcdef")
			} else {
				if _, err = d.Read(t.Context(), r, "phone"); err != nil {
					t.Fatal(err)
				}
				switch mode {
				case "mtime":
					now := time.Now().Add(-time.Hour)
					err = os.Chtimes(p, now, now)
				case "wrong_version":
					d.Version.MtimeUnixNano++
				case "remove":
					err = r.Remove("docs")
				case "overlap":
					err = r.Add("deny", root, files.Permissions{})
				}
				if err != nil {
					t.Fatal(err)
				}
			}
			if _, err := d.Read(t.Context(), r, "phone"); err == nil {
				t.Fatal("accepted invalid range")
			}
			if _, err := (FinishDownload{"finish_download", e.FileID, e.Version}).Finish(t.Context(), r, "phone"); err == nil {
				t.Fatal("accepted invalid finish")
			}
		})
	}
}
