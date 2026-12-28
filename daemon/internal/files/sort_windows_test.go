package files

import (
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"golang.org/x/sys/windows"
)

func TestExplorerOrder(t *testing.T) {
	for _, tc := range []struct{ a, b string }{
		{"第2集.mp4", "第10集.mp4"}, {"file2", "file10"}, {"EP2", "ep10"}, {"alpha", "BETA"}, {"A.txt", "a.txt"},
	} {
		o := BrowseOrder{}
		a, b := o.child(state{}, tc.a), o.child(state{}, tc.b)
		if o.compare(a, b) >= 0 || o.compare(b, a) <= 0 {
			t.Fatalf("expected %q < %q", tc.a, tc.b)
		}
	}

	for _, tc := range []struct {
		by   string
		desc bool
		want string
	}{
		{"name", false, "dir2 dir10 dir11 a10.z b2.TXT b10.txt c"},
		{"name", true, "dir11 dir10 dir2 c b10.txt b2.TXT a10.z"},
		{"modified", false, "dir11 dir2 dir10 b2.TXT b10.txt c a10.z"},
		{"modified", true, "dir2 dir10 dir11 a10.z c b2.TXT b10.txt"},
		{"size", false, "dir2 dir10 dir11 c b2.TXT b10.txt a10.z"},
		{"size", true, "dir2 dir10 dir11 a10.z b2.TXT b10.txt c"},
		{"type", false, "dir2 dir10 dir11 c b2.TXT b10.txt a10.z"},
		{"type", true, "dir2 dir10 dir11 a10.z b2.TXT b10.txt c"},
	} {
		o := BrowseOrder{tc.by, tc.desc}
		child := func(name string, size, modified int64) browseChild {
			s := state{version: FileVersion{Size: size, MtimeUnixNano: modified}}
			if strings.HasPrefix(name, "dir") {
				s.attrs = windows.FILE_ATTRIBUTE_DIRECTORY
			}
			return o.child(s, name)
		}
		entries := []browseChild{child("b10.txt", 2, 1), child("dir10", 5, 2), child("a10.z", 3, 3),
			child("dir2", 8, 2), child("b2.TXT", 2, 1), child("c", 1, 2), child("dir11", 0, 1)}
		page, _ := o.page(entries, 0, 0)
		var names []string
		for _, item := range page {
			names = append(names, item.name)
		}
		if got := strings.Join(names, " "); got != tc.want {
			t.Errorf("%+v got %q, want %q", o, got, tc.want)
		}
	}
}

func TestSortedPageGrantsOnlyReturnedChildren(t *testing.T) {
	r, root := fixture(t)
	for _, n := range []int{10, 20, 2, 1, 3} {
		must(t, os.WriteFile(filepath.Join(root, fmt.Sprintf("EP%d", n)), make([]byte, n), 0600))
	}
	must(t, os.Mkdir(filepath.Join(root, "folder"), 0700))
	private := filepath.Join(root, "private")
	must(t, os.Mkdir(private, 0700))
	must(t, r.Add("hidden", private, Permissions{}))
	must(t, os.Link(filepath.Join(root, "EP1"), filepath.Join(root, "unsafe")))
	must(t, os.WriteFile(filepath.Join(root, "folder", "EP4"), nil, 0600))

	target := Path("main", "")
	page, more, err := r.ListPageOrdered(t.Context(), device, target, "", 2, 2, BrowseOrder{By: "size", Desc: true})
	must(t, err)
	if !more || len(page) != 2 || page[0].Name != "EP10" || page[1].Name != "EP3" {
		t.Fatalf("unexpected page %+v, more=%v", page, more)
	}
	if len(r.tokens) != 2 || r.tokens[page[0].FileID].rel != "EP10" || r.tokens[page[1].FileID].rel != "EP3" || len(r.readers) != 0 {
		t.Fatal("skipped, hidden, or lookahead child granted")
	}
	page, err = r.ListPage(t.Context(), device, target, "", 4, 2)
	must(t, err)
	if len(page) != 1 || page[0].Name != "EP20" || len(r.tokens) != 3 {
		t.Fatalf("unexpected default final page %+v", page)
	}
	page, more, err = r.ListPageOrdered(t.Context(), device, target, "", 100, 2, BrowseOrder{})
	must(t, err)
	if len(page) != 0 || more || len(r.tokens) != 3 {
		t.Fatal("empty page granted IDs")
	}
	found, err := r.Search(t.Context(), device, target, "ep")
	must(t, err)
	if len(found) != 5 || !slices.ContainsFunc(found, func(e Entry) bool { return e.Name == "EP4" }) {
		t.Fatalf("recursive search lost child %+v", found)
	}
}
