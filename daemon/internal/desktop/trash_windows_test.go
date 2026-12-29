package desktop

import (
	"crypto/rand"
	"path/filepath"
	"testing"
	"time"

	"pane/daemon/internal/admin"
	"pane/daemon/internal/crypto"
	"pane/daemon/internal/files"
	"pane/daemon/internal/store"
)

func TestTrashBridgeAndController(t *testing.T) {
	dir, root := t.TempDir(), t.TempDir()
	c := launch(t, dir)
	perms := files.Permissions{Browse: true, Recycle: true}
	_, err := c.handle(request{Method: "add", Target: "movies", Path: root, Permissions: perms})
	check(t, err)
	shares, err := c.ListShares()
	check(t, err)
	if len(shares) != 1 || shares[0].Permissions != perms {
		t.Fatal(shares)
	}
	check(t, c.Close())

	db, err := store.OpenHost(filepath.Join(dir, "host.db"))
	check(t, err)
	key, err := crypto.NewIdentity()
	check(t, err)
	secret := make([]byte, 32)
	rand.Read(secret)
	check(t, db.Pair("phone", key.SPKI(), secret, time.Now()))
	var tags []store.TrashTag
	for _, name := range []string{"restore", "missing", "prune"} {
		tag, err := db.TagTrash("phone", store.TrashTag{ShareID: "movies", RelativePath: name, Name: name})
		check(t, err)
		tags = append(tags, tag)
	}
	check(t, db.Close())
	c = launch(t, dir)
	status, err := c.Status()
	check(t, err)
	if status.TrashCount != 3 {
		t.Fatal("missing count")
	}
	list, err := c.handle(request{Method: "trash"})
	check(t, err)
	items := list.([]admin.AdminTrashItem)
	if len(items) != 3 || items[0].Exists {
		t.Fatal(items)
	}
	_, err = c.handle(request{Method: "restoreTrash", Target: tags[0].ID})
	check(t, err)
	req, ok := parseRequest(`{"key":"k","id":9,"method":"recycleTrash","ids":["`+tags[1].ID+`"],"reviewRefs":{"`+tags[1].ID+`":"`+items[1].ReviewRef+`"}}`, "k")
	if !ok {
		t.Fatal("cannot send confirmed IDs")
	}
	res, err := c.handle(req)
	check(t, err)
	if ids := res.(admin.RecycleResult).Missing; len(ids) != 1 || ids[0] != tags[1].ID {
		t.Fatal(res)
	}
	result, err := c.handle(request{Method: "pruneTrash"})
	check(t, err)
	if result.(admin.PruneResult).Pruned != 1 {
		t.Fatal(result)
	}
	status, err = c.Status()
	check(t, err)
	if status.TrashCount != 0 {
		t.Fatal("stale count")
	}
	if _, err = c.handle(request{Method: "trash/recycle-os"}); err != errAdmin {
		t.Fatal("forwarded raw command")
	}
}
