package server

import (
	"bytes"
	"crypto/rand"
	"database/sql"
	"encoding/binary"
	"encoding/json/v2"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"golang.org/x/sys/windows"
	"pane/daemon/internal/admin"
	"pane/daemon/internal/crypto"
	"pane/daemon/internal/files"
	"pane/daemon/internal/idempotency"
	"pane/daemon/internal/store"
	"pane/daemon/internal/transfer"
)

func trashFixture(t *testing.T) *fixture {
	t.Helper()
	s, a := launch(t, t.TempDir())
	share := admin.Share{ID: "movies", Path: t.TempDir(), Permissions: files.Permissions{Browse: true, Search: true, Stat: true, Organize: true, Recycle: true}}
	must(t, a.Call(t.Context(), "share/add", share, nil))
	key, err := crypto.NewIdentity()
	must(t, err)
	pin, secret := pairPhone(t, s, a, "phone", key, "")
	clear(secret)
	return &fixture{s: s, a: a, share: share, key: key, pin: pin, p: connect(t, s.businessListener, key, pin)}
}

func (x *fixture) tag(t *testing.T, rel string) store.TrashTag {
	t.Helper()
	var tag store.TrashTag
	x.p.raw("POST", "trash/tag", tagRequest{x.share.ID, rel, x.p.statFile(rel).Version}, &tag, 200)
	if !crypto.ValidNonce(tag.ID) || tag.TaggedByDevice != "phone" || tag.TaggedAt.Location() != time.UTC || tag.ShareID != "movies" || tag.RelativePath != rel || tag.Name != filepath.Base(rel) {
		t.Fatal(tag)
	}
	return tag
}

func (x *fixture) listFiles(kind string, target any, cursor string) page {
	x.p.t.Helper()
	req := map[string]any{"kind": kind, "target": target}
	if kind == "search" {
		req["query"] = "clip"
	}
	if cursor != "" {
		req["cursor"] = cursor
	}
	var p page
	x.p.call("files/"+kind, req, &p)
	return p
}

func TestTrashPhone(t *testing.T) {
	x := trashFixture(t)
	path := filepath.Join(x.share.Path, "clip.mp4")
	data := []byte("original")
	must(t, os.WriteFile(path, data, 0600))
	target := transfer.SharePath{ShareID: "movies", RelativePath: "clip.mp4"}
	src := x.p.statFile(target.RelativePath)
	req := tagRequest{"movies", target.RelativePath, src.Version}
	x.p.raw("POST", "trash/tag", tagRequest{"movies", "", src.Version}, nil, 400)
	x.p.raw("POST", "trash/tag", map[string]any{"shareId": "movies", "relativePath": "clip.mp4", "fileVersion": src.Version, "extra": true}, nil, 400)
	x.p.raw("POST", "trash/restore", map[string]string{"id": "missing", "other": "bad"}, nil, 400)
	x.p.raw("POST", "trash/restore", admin.ID{ID: "missing"}, nil, 404)
	x.p.raw("GET", "trash/list?shareId=movies", nil, nil, 400)
	x.p.raw("POST", "trash/list", nil, nil, 405)
	x.p.do("POST", "/trash/recycle-os", nil, nil, 404)
	x.p.raw("POST", "trash/recycle-os", nil, nil, 404)
	var rejected files.Rejection
	stale := req
	stale.Version.Size++
	x.p.raw("POST", "trash/tag", stale, &rejected, 403)
	if rejected != files.Reject(files.VersionMismatch) {
		t.Fatal(rejected)
	}
	deny := admin.Share{ID: "deny", Path: x.share.Path}
	must(t, x.a.Call(t.Context(), "share/add", deny, nil))
	x.p.raw("POST", "trash/tag", req, &rejected, 403)
	if rejected != files.Reject(files.AccessDenied) {
		t.Fatal(rejected)
	}
	must(t, x.a.Call(t.Context(), "share/remove", admin.ID{ID: "deny"}, nil))
	root := transfer.SharePath{ShareID: "movies"}
	if got := x.listFiles("browse", root, ""); len(got.Entries) != 1 {
		t.Fatal(got)
	}
	tag := x.tag(t, "clip.mp4")
	req.RelativePath = "CLIP.MP4"
	var retag store.TrashTag
	x.p.raw("POST", "trash/tag", req, &retag, 200)
	if retag.ID != tag.ID || retag.RelativePath != "clip.mp4" || retag.Version != src.Version || retag.IsDirectory {
		t.Fatal(retag)
	}
	got, err := os.ReadFile(path)
	must(t, err)
	if !bytes.Equal(got, data) || x.p.statFile("clip.mp4").Version != src.Version {
		t.Fatal("tag modified disk")
	}
	for _, op := range []string{"browse", "search"} {
		if got := x.listFiles(op, root, ""); len(got.Entries) != 0 || got.Next != "" {
			t.Fatal(got)
		}
	}
	// Existing recoverable_delete never opts into the local confirmation path.
	b := binding(t, "recycle", idempotency.Body{Target: target, Arguments: map[string]any{"mode": "recycle_only", "failClosed": true}})
	x.p.post("/v1/files/recycle", "control", map[string]any{"kind": "recoverable_delete", "target": target, "mode": "recycle_only", "failClosed": true, "binding": b}, &rejected, 403, nil)
	if rejected.Code != files.RecycleUnavailable {
		t.Fatal(rejected)
	}
	x.reconnect(t, true)
	raw, _ := x.p.do("GET", "/v1/trash/list", nil, nil, 200)
	var tags []store.TrashTag
	must(t, json.Unmarshal(raw, &tags, json.RejectUnknownMembers(true)))
	if len(tags) != 1 || tags[0] != retag || !bytes.Contains(raw, []byte(`Z"`)) {
		t.Fatalf("%s", raw)
	}
	must(t, x.a.Call(t.Context(), "share/add", deny, nil))
	raw, _ = x.p.do("GET", "/v1/trash/list", nil, nil, 200)
	if string(raw) != "[]" {
		t.Fatal(string(raw))
	}
	x.p.raw("POST", "trash/restore", admin.ID{ID: tag.ID}, &rejected, 403)
	if rejected.Code != files.AccessDenied {
		t.Fatal(rejected)
	}
	must(t, x.a.Call(t.Context(), "share/remove", admin.ID{ID: "deny"}, nil))
	x.p.raw("POST", "trash/restore", admin.ID{ID: tag.ID}, nil, 204)
	if got := x.listFiles("browse", root, ""); len(got.Entries) != 1 || got.Entries[0].Name != "clip.mp4" {
		t.Fatal(got)
	}
	tag = x.tag(t, "clip.mp4")
	must(t, os.Rename(path, path+".moved"))
	raw, _ = x.p.do("GET", "/v1/trash/list", nil, nil, 200)
	if string(raw) != "[]" {
		t.Fatal(string(raw))
	}
	if _, err = x.s.db.GetTrash(tag.ID); !errors.Is(err, sql.ErrNoRows) {
		t.Fatal("stale tag", err)
	}
}

func TestTrashExactReview(t *testing.T) {
	x := trashFixture(t)
	path := filepath.Join(x.share.Path, "clip")
	must(t, os.WriteFile(path, []byte("old"), 0600))
	tag := x.tag(t, "clip")
	calls := 0
	x.s.recycleItem = func(target *files.RecycleTarget) error {
		calls++
		if target.Path() != path {
			return fmt.Errorf("unexpected recycle path %q", target.Path())
		}
		return nil
	}
	list := func() admin.AdminTrashItem {
		t.Helper()
		var items []admin.AdminTrashItem
		must(t, x.a.Call(t.Context(), "trash", nil, &items))
		if len(items) != 1 || items[0].ReviewRef == "" {
			t.Fatal(items)
		}
		return items[0]
	}
	confirm := func(ref string, stale bool) {
		t.Helper()
		var result admin.RecycleResult
		req := admin.RecycleRequest{IDs: []string{tag.ID}}
		if ref != "" {
			req.ReviewRefs = map[string]string{tag.ID: ref}
		}
		must(t, x.a.Call(t.Context(), "trash/confirm", req, &result))
		if stale {
			if calls != 0 || result.Code != "review_stale" || !slices.Equal(result.Failed, req.IDs) || len(result.Recycled) != 0 {
				t.Fatal(result, calls)
			}
		} else if calls != 1 || !slices.Equal(result.Recycled, req.IDs) || result.Code != "" {
			t.Fatal(result, calls)
		}
	}
	before := list()
	confirm("", true)
	var empty admin.RecycleResult
	must(t, x.a.Call(t.Context(), "trash/confirm", admin.RecycleRequest{IDs: []string{tag.ID}, ReviewRefs: map[string]string{}}, &empty))
	if empty.Code != "review_stale" || calls != 0 {
		t.Fatal(empty, calls)
	}
	confirm(before.ReviewRef+"bad", true)
	must(t, os.Rename(path, path+".moved"))
	confirm(before.ReviewRef, true)
	missing := list()
	if missing.Exists {
		t.Fatal(missing)
	}
	must(t, os.Rename(path+".moved", path))
	confirm(missing.ReviewRef, true)
	must(t, os.WriteFile(path, []byte("reviewed"), 0600))
	confirm(before.ReviewRef, true)
	edited := list()
	if edited.CurrentSize != 8 || edited.ReviewRef == before.ReviewRef || edited.VersionMatches {
		t.Fatal(edited)
	}
	// Restore both the size and last-write timestamp. NTFS change time
	// must still distinguish the two reviews.
	stamp := time.Unix(0, edited.CurrentMtimeUnixNano)
	time.Sleep(10 * time.Millisecond)
	must(t, os.WriteFile(path, []byte("tampered"), 0600))
	must(t, os.Chtimes(path, stamp, stamp))
	confirm(edited.ReviewRef, true)
	fresh := list()
	if fresh.CurrentMtimeUnixNano != edited.CurrentMtimeUnixNano || fresh.ReviewRef == edited.ReviewRef {
		t.Fatal(fresh)
	}
	tag = x.tag(t, "clip")
	confirm(fresh.ReviewRef, true)
	confirm(list().ReviewRef, false)
	if _, err := x.s.db.GetTrash(tag.ID); !errors.Is(err, sql.ErrNoRows) {
		t.Fatal(err)
	}
}

func TestTrashConfirmationCannotFollowReplacement(t *testing.T) {
	x := trashFixture(t)
	path := filepath.Join(x.share.Path, "clip")
	must(t, os.WriteFile(path, []byte("A"), 0600))
	first := x.tag(t, "clip")
	var review []admin.AdminTrashItem
	must(t, x.a.Call(t.Context(), "trash/list", nil, &review))
	if len(review) != 1 || review[0].ID != first.ID {
		t.Fatal(review)
	}
	must(t, os.Rename(path, path+".original"))
	must(t, os.WriteFile(path, []byte("B"), 0600))
	second := x.tag(t, "clip")
	if second.Version.FileID == first.Version.FileID || second.ID == first.ID {
		t.Fatal("replacement reused the reviewed ID")
	}
	var result admin.RecycleResult
	must(t, x.a.Call(t.Context(), "trash/recycle-os", admin.RecycleRequest{IDs: []string{review[0].ID}, ReviewRefs: map[string]string{first.ID: review[0].ReviewRef}}, &result))
	if !slices.Equal(result.Failed, []string{first.ID}) || len(result.Recycled)+len(result.Missing) != 0 {
		t.Fatal(result)
	}
	data, err := os.ReadFile(path)
	must(t, err)
	if string(data) != "B" || x.p.statFile("clip").Version != second.Version {
		t.Fatal("stale confirmation changed the replacement")
	}
	tags, err := x.s.db.ListTrash()
	must(t, err)
	if len(tags) != 1 || tags[0] != second {
		t.Fatal(tags)
	}
}

func TestTrashCaseOnlyRenameRestore(t *testing.T) {
	x := trashFixture(t)
	oldPath := filepath.Join(x.share.Path, "clip")
	must(t, os.WriteFile(oldPath, []byte("movie"), 0600))
	first := x.tag(t, "clip")
	must(t, os.Rename(oldPath, filepath.Join(x.share.Path, "CLIP")))
	second := x.tag(t, "CLIP")
	var list []store.TrashTag
	x.p.raw("GET", "trash/list", nil, &list, 200)
	if first.ID != second.ID || len(list) != 1 || list[0] != second {
		t.Fatal(first, second, list)
	}
	x.p.raw("POST", "trash/restore", admin.ID{ID: second.ID}, nil, 204)
	page := x.listFiles("browse", transfer.SharePath{ShareID: "movies"}, "")
	if len(page.Entries) != 1 || page.Entries[0].Name != "CLIP" {
		t.Fatal("restored file still hidden", page)
	}
}

func TestTrashListLimitAndPruning(t *testing.T) {
	x := trashFixture(t)
	add := func(name string) store.TrashTag {
		t.Helper()
		tag, err := x.s.db.TagTrash("phone", store.TrashTag{ShareID: x.share.ID, RelativePath: name, Name: name})
		must(t, err)
		return tag
	}
	oldest := add("already-missing")
	for i := range maxTrashList + 1 {
		name := fmt.Sprintf("clip%04d", i)
		must(t, os.WriteFile(filepath.Join(x.share.Path, name), nil, 0600))
		add(name)
	}
	all, err := x.s.db.ListTrash()
	must(t, err)
	var review []admin.AdminTrashItem
	must(t, x.a.Call(t.Context(), "trash/list", nil, &review))
	var phone []store.TrashTag
	x.p.raw("GET", "trash/list", nil, &phone, 200)
	if len(review) != maxTrashList || len(phone) != maxTrashList {
		t.Fatal("wrong list size", len(review), len(phone))
	}
	for i, item := range review {
		if item.TrashTag != all[i] || phone[i] != all[i] {
			t.Fatal("wrong order at", i)
		}
	}
	if _, err := x.s.db.GetTrash(oldest.ID); !errors.Is(err, sql.ErrNoRows) {
		t.Fatal("phone list stopped pruning beyond the cap", err)
	}
	if _, err := x.s.db.GetTrash(all[maxTrashList].ID); err != nil {
		t.Fatal("truncated live tag was pruned", err)
	}
	// Missing tags beyond one batch must all be pruned without skipping
	// rows when the batch cursor itself was deleted.
	for i := range 130 {
		add(fmt.Sprintf("missing%03d", i))
	}
	var result admin.PruneResult
	must(t, x.a.Call(t.Context(), "trash/prune", nil, &result))
	if result.Pruned != 130 {
		t.Fatal(result)
	}
}

func TestTrashListByteBudget(t *testing.T) {
	x := trashFixture(t)
	// Inflate the stored display text to exercise both byte ceilings with
	// a small number of actual files. Include characters escaped by JSON.
	for i := range 10 {
		path := fmt.Sprintf("clip%d", i)
		must(t, os.WriteFile(filepath.Join(x.share.Path, path), nil, 0600))
		_, err := x.s.db.TagTrash("phone", store.TrashTag{ShareID: x.share.ID, RelativePath: path, Name: strings.Repeat("\\", 512<<10)})
		must(t, err)
	}
	var review []admin.AdminTrashItem
	must(t, x.a.Call(t.Context(), "trash/list", nil, &review))
	var phone []store.TrashTag
	x.p.raw("GET", "trash/list", nil, &phone, 200)
	if len(review) != 3 || len(phone) != 7 || review[0].ID != phone[0].ID {
		t.Fatal("unexpected sizes", len(review), len(phone))
	}
}

func TestTrashPagesAndOrganize(t *testing.T) {
	x := trashFixture(t)
	root := x.share.Path
	must(t, os.MkdirAll(filepath.Join(root, "clipFolder", "deep"), 0700))
	must(t, os.WriteFile(filepath.Join(root, "clipFolder", "deep", "clip-child"), nil, 0600))
	for i := range 258 {
		must(t, os.WriteFile(filepath.Join(root, fmt.Sprintf("clip%03d", i)), nil, 0600))
	}
	dirID := x.p.statFile("clipFolder/deep").FileID
	folder := x.tag(t, "clipFolder")
	if !folder.IsDirectory {
		t.Fatal(folder)
	}
	x.tag(t, "clip000")
	for _, kind := range []string{"browse", "search"} {
		for _, ref := range []any{transfer.SharePath{ShareID: "movies", RelativePath: "clipFolder"}, map[string]string{"fileId": dirID}} {
			if p := x.listFiles(kind, ref, ""); len(p.Entries) != 0 || p.Next != "" {
				t.Fatal("descendant leak", p)
			}
		}
		share := transfer.SharePath{ShareID: "movies"}
		first := x.listFiles(kind, share, "")
		second := x.listFiles(kind, share, first.Next)
		if len(first.Entries) != 256 || first.Next != "256" || len(second.Entries) != 1 || second.Next != "" {
			t.Fatal(kind, len(first.Entries), first.Next, len(second.Entries), second.Next)
		}
		seen := map[string]bool{}
		for _, entry := range append(first.Entries, second.Entries...) {
			seen[entry.Name] = true
		}
		for i := 1; i <= 257; i++ {
			if !seen[fmt.Sprintf("clip%03d", i)] {
				t.Fatalf("%s lost visible entry %d", kind, i)
			}
		}
	}
	x.tag(t, "clip257")
	for _, kind := range []string{"browse", "search"} {
		p := x.listFiles(kind, transfer.SharePath{ShareID: "movies"}, "")
		if len(p.Entries) != 256 || p.Next != "" {
			t.Fatal("spurious last page", kind, len(p.Entries), p.Next)
		}
	}
	must(t, os.Rename(filepath.Join(root, "clip257"), filepath.Join(root, "moved")))
	for _, pair := range [][2]string{{"clip000", "free"}, {"clip001", "CLIP257"}, {"clip002", "clipFolder/deep/new"}} {
		source := map[string]string{"fileId": x.p.statFile(pair[0]).FileID}
		dest := transfer.SharePath{ShareID: "movies", RelativePath: pair[1]}
		b := binding(t, "rename", idempotency.Body{Target: dest, Arguments: map[string]any{"source": source}})
		var rejection files.Rejection
		x.p.post("/v1/files/organize", "control", map[string]any{"kind": "organize", "source": source, "destination": dest, "binding": b}, &rejection, 403, nil)
		if rejection.Code != files.AccessDenied {
			t.Fatal(rejection)
		}
	}
}

func TestTrashDirectoryOrganize(t *testing.T) {
	x := trashFixture(t)
	root := x.share.Path
	for _, folder := range []string{"clip", "clips", "archive"} {
		must(t, os.MkdirAll(filepath.Join(root, folder, "sub"), 0700))
		must(t, os.WriteFile(filepath.Join(root, folder, "sub", "file"), []byte(folder), 0600))
	}
	tag := x.tag(t, "clips/sub/file")
	organize := func(op string, src any, to string, allowed bool) {
		t.Helper()
		dst := transfer.SharePath{ShareID: "movies", RelativePath: to}
		b := binding(t, op, idempotency.Body{Target: dst, Arguments: map[string]any{"source": src}})
		req := map[string]any{"kind": "organize", "source": src, "destination": dst, "binding": b}
		if allowed {
			x.checkReceipt(t, "files/organize", req, b)
			return
		}
		var rejection files.Rejection
		x.p.post("/v1/files/organize", "control", req, &rejection, 403, nil)
		if rejection != files.Reject(files.AccessDenied) {
			t.Fatal(rejection)
		}
		if _, err := os.Lstat(filepath.Join(root, to)); !os.IsNotExist(err) {
			t.Fatalf("unexpected destination %q: %v", to, err)
		}
	}
	byID := func(rel string) any {
		return map[string]string{"fileId": x.p.statFile(rel).FileID}
	}
	// A sibling with the same prefix is safe to relocate.
	organize("rename", byID("clip"), "clean", true)
	organize("move", byID("clean"), "archive/moved", true)
	for _, old := range []string{"clip", "clean"} {
		if _, err := os.Lstat(filepath.Join(root, old)); !os.IsNotExist(err) {
			t.Fatalf("old directory %q: %v", old, err)
		}
	}
	data, err := os.ReadFile(filepath.Join(root, "archive", "moved", "sub", "file"))
	must(t, err)
	if string(data) != "clip" {
		t.Fatal("nested file changed")
	}

	organize("rename", byID("clips"), "blocked", false)
	organize("move", transfer.SharePath{ShareID: "movies", RelativePath: "CLIPS"}, "archive/blocked", false)
	alias := x.share
	alias.ID = "alias"
	must(t, x.a.Call(t.Context(), "share/add", alias, nil))
	organize("move", transfer.SharePath{ShareID: alias.ID, RelativePath: "clips"}, "archive/blocked", false)
	if x.p.statFile(tag.RelativePath).Version != tag.Version {
		t.Fatal("tagged file changed")
	}
	hidden := transfer.SharePath{ShareID: "movies", RelativePath: "clips/sub"}
	if p := x.listFiles("browse", hidden, ""); len(p.Entries) != 0 {
		t.Fatal("tagged file became visible", p)
	}
	// A tag remains active until restored or pruned, even if the PC has
	// moved its parent away. Do not publish a tree beneath that old tag.
	must(t, os.Rename(filepath.Join(root, "clips"), filepath.Join(root, "elsewhere")))
	organize("move", byID("archive/moved"), "CLIPS", false)
	tags, err := x.s.db.ListTrash()
	must(t, err)
	if len(tags) != 1 || tags[0] != tag {
		t.Fatal("trash tag changed", tags)
	}
}

func TestTrashAdminReview(t *testing.T) {
	x := trashFixture(t)
	path := filepath.Join(x.share.Path, "clip")
	must(t, os.WriteFile(path, []byte("old"), 0600))
	tag := x.tag(t, "clip")
	list := func() admin.AdminTrashItem {
		t.Helper()
		var items []admin.AdminTrashItem
		must(t, x.a.Call(t.Context(), "trash/list", nil, &items))
		if len(items) != 1 || items[0].TrashTag != tag || items[0].FullPath != path {
			t.Fatal(items)
		}
		return items[0]
	}
	if got := list(); !got.Exists || !got.VersionMatches {
		t.Fatal(got)
	}
	must(t, os.WriteFile(path, []byte("modified"), 0600))
	if got := list(); !got.Exists || got.VersionMatches {
		t.Fatal(got)
	}
	must(t, x.a.Call(t.Context(), "trash/restore", admin.ID{ID: tag.ID}, nil))
	if got := x.listFiles("browse", transfer.SharePath{ShareID: "movies"}, ""); len(got.Entries) != 1 {
		t.Fatal(got)
	}
	tag = x.tag(t, "clip")
	must(t, os.Rename(path, path+".moved"))
	if got := list(); got.Exists || got.VersionMatches {
		t.Fatal(got)
	}
	var result admin.PruneResult
	must(t, x.a.Call(t.Context(), "trash/prune", nil, &result))
	if result.Pruned != 1 {
		t.Fatal(result)
	}
	if _, err := x.s.db.GetTrash(tag.ID); !errors.Is(err, sql.ErrNoRows) {
		t.Fatal(err)
	}
}

func TestTrashUnverifiableTagIsNotMissing(t *testing.T) {
	x := trashFixture(t)
	path := filepath.Join(x.share.Path, "clip")
	must(t, os.WriteFile(path, []byte("keep"), 0600))
	tag := x.tag(t, "clip")
	must(t, os.Link(path, filepath.Join(t.TempDir(), "other")))
	raw, _ := x.p.do("GET", "/v1/trash/list", nil, nil, 200)
	if string(raw) != "[]" {
		t.Fatal("unsafe tag exposed")
	}
	var pruned admin.PruneResult
	must(t, x.a.Call(t.Context(), "trash/prune", nil, &pruned))
	if pruned.Pruned != 0 {
		t.Fatal("pruned an inaccessible tag")
	}
	var result admin.RecycleResult
	must(t, x.a.Call(t.Context(), "trash/recycle-os", admin.RecycleRequest{IDs: []string{tag.ID}}, &result))
	if !slices.Equal(result.Failed, []string{tag.ID}) || len(result.Recycled)+len(result.Missing) != 0 {
		t.Fatal(result)
	}
	if got, err := x.s.db.GetTrash(tag.ID); err != nil || got != tag {
		t.Fatal(got, err)
	}
	if data, err := os.ReadFile(path); err != nil || string(data) != "keep" {
		t.Fatal("touched unsafe target", err)
	}
}

// Restore exactly the fixture's $R data and retire only its matching $I
// metadata. Never scan for an unbound original name or empty a user's bin.
func recycleFixture(t *testing.T, dir string) string {
	t.Helper()
	if !strings.EqualFold(filepath.VolumeName(dir), "D:") {
		t.Skip("requires isolated D: test area")
	}
	suffix := ".p" + rand.Text()[:12]
	name := "review-" + rand.Text()[:8] + suffix
	path := filepath.Join(dir, name)
	user, err := windows.GetCurrentProcessToken().GetTokenUser()
	must(t, err)
	bin := filepath.Join(filepath.VolumeName(dir)+`\`, "$Recycle.Bin", user.User.Sid.String())
	matches := func() []string {
		paths, err := filepath.Glob(filepath.Join(bin, "$?*"+suffix))
		must(t, err)
		return paths
	}
	if len(matches()) != 0 {
		t.Fatal("test suffix collision")
	}
	data := []byte("local PC review")
	must(t, os.WriteFile(path, data, 0600))
	old, err := os.Stat(path)
	must(t, err)
	if !os.SameFile(old, old) {
		t.Fatal("no source identity")
	}
	t.Cleanup(func() {
		pair := matches()
		if len(pair) == 0 {
			if _, err := os.Stat(path); err != nil {
				t.Fatal("no original or bin pair", err)
			}
			return
		}
		if len(pair) != 2 {
			t.Fatalf("unexpected test bin residue %v", pair)
		}
		meta, item := pair[0], pair[1]
		if !strings.HasPrefix(filepath.Base(item), "$R") || filepath.Base(meta) != "$I"+filepath.Base(item)[2:] {
			t.Fatal(pair)
		}
		moved, err := os.Stat(item)
		must(t, err)
		info, err := os.ReadFile(meta)
		must(t, err)
		wide, err := windows.UTF16FromString(path)
		must(t, err)
		original, err := binary.Append(nil, binary.LittleEndian, wide)
		must(t, err)
		if !os.SameFile(old, moved) || !bytes.Contains(info, original) {
			t.Fatal("unverified bin item", pair)
		}
		must(t, os.Rename(item, path))
		must(t, os.Remove(meta))
		got, err := os.ReadFile(path)
		must(t, err)
		if !bytes.Equal(got, data) || len(matches()) != 0 {
			t.Fatal("test restore failed", matches())
		}
		t.Log("confirmed and restored one matching $I/$R pair, test bin residue=0")
	})
	return name
}

func TestTrashAdminRecycleOS(t *testing.T) {
	x := trashFixture(t)
	name := recycleFixture(t, x.share.Path)
	tagged := x.tag(t, name)
	for _, n := range []string{"missing", "changed"} {
		must(t, os.WriteFile(filepath.Join(x.share.Path, n), []byte(n), 0600))
	}
	gone, changed := x.tag(t, "missing"), x.tag(t, "changed")
	for _, n := range []string{"missing", "changed"} {
		path := filepath.Join(x.share.Path, n)
		must(t, os.Rename(path, path+".old"))
	}
	replacement := filepath.Join(x.share.Path, "changed")
	must(t, os.WriteFile(replacement, []byte("replacement"), 0600))
	var items []admin.AdminTrashItem
	must(t, x.a.Call(t.Context(), "trash/list", nil, &items))
	refs := map[string]string{}
	for _, item := range items {
		refs[item.ID] = item.ReviewRef
	}
	var result admin.RecycleResult
	must(t, x.a.Call(t.Context(), "trash/recycle-os", admin.RecycleRequest{IDs: []string{tagged.ID, gone.ID, changed.ID}, ReviewRefs: refs}, &result))
	if !slices.Equal(result.Recycled, []string{tagged.ID}) || !slices.Equal(result.Missing, []string{gone.ID}) || !slices.Equal(result.Failed, []string{changed.ID}) {
		t.Fatal(result)
	}
	if _, err := os.Stat(filepath.Join(x.share.Path, name)); !errors.Is(err, os.ErrNotExist) {
		t.Fatal("not recycled", err)
	}
	tags, err := x.s.db.ListTrash()
	must(t, err)
	if len(tags) != 1 || tags[0] != changed {
		t.Fatal(tags)
	}
	got, err := os.ReadFile(replacement)
	must(t, err)
	if string(got) != "replacement" {
		t.Fatal("replacement touched")
	}
}
