package server

import (
	"os"
	"path/filepath"
	"testing"

	"pane/daemon/internal/admin"
	"pane/daemon/internal/files"
	"pane/daemon/internal/transfer"
)

func TestResolveHTTP2(t *testing.T) {
	x := trashFixture(t)
	byVersion := map[files.FileVersion]string{}
	for _, rel := range []string{"media/deep/A/clip.mp4", "media/deep/B/clip.mp4"} {
		path := filepath.Join(x.share.Path, rel)
		must(t, os.MkdirAll(filepath.Dir(path), 0700))
		must(t, os.WriteFile(path, []byte(rel), 0600))
		byVersion[x.p.statFile(rel).Version] = rel
	}
	hits := x.listFiles("search", transfer.SharePath{ShareID: "movies", RelativePath: "media"}, "").Entries
	if len(hits) != 2 {
		t.Fatal(hits)
	}
	var req files.ResolveRequest
	const route = "files/resolve"
	for _, e := range hits {
		req = files.ResolveRequest{ShareID: "movies", RootPath: "media", FileID: e.FileID, Version: e.Version}
		var got transfer.SharePath
		x.p.raw("POST", route, req, &got, 200)
		if got.ShareID != "movies" || got.RelativePath != byVersion[e.Version] || got.RelativePath == "" {
			t.Fatal(got)
		}
		delete(byVersion, e.Version)
	}
	x.p.raw("GET", route, nil, nil, 405)
	x.p.raw("POST", route, map[string]any{"shareId": "movies", "fileId": req.FileID, "fileVersion": req.Version}, nil, 400)
	x.p.raw("POST", route+"?extra=1", req, nil, 400)
	remotePhone(t, x.s, x.a, "other").raw("POST", route, req, nil, 404)
	bad := req
	bad.RootPath = "med"
	x.p.raw("POST", route, bad, nil, 403)
	bad = req
	bad.Version.MtimeUnixNano++
	x.p.raw("POST", route, bad, nil, 409)
	tag := x.tag(t, "media/deep")
	x.p.raw("POST", route, req, nil, 403)
	x.p.raw("POST", "trash/restore", admin.ID{ID: tag.ID}, nil, 204)
	x.p.raw("POST", route, req, nil, 200)
	rel := x.p.statFile("media/deep/A/clip.mp4")
	moved := files.ResolveRequest{ShareID: "movies", RootPath: "media", FileID: rel.FileID, Version: rel.Version}
	must(t, os.Rename(filepath.Join(x.share.Path, "media/deep/A/clip.mp4"), filepath.Join(x.share.Path, "moved.mp4")))
	x.p.raw("POST", route, moved, nil, 409)
	for _, perm := range []files.Permissions{{Stat: true, Search: true}, {Stat: true, Browse: true}} {
		must(t, x.a.Call(t.Context(), "share/update", admin.ShareUpdate{ID: "movies", Permissions: perm}, nil))
		x.p.raw("POST", route, req, nil, 404)
		live := x.p.statFile("media/deep/B/clip.mp4")
		req.FileID, req.Version = live.FileID, live.Version
		x.p.raw("POST", route, req, nil, 403)
	}
}
