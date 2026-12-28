package files

import (
	"cmp"
	"path/filepath"
	"slices"
	"strings"
	"unsafe"

	"golang.org/x/sys/windows"
)

var strCmpLogicalW = windows.NewLazySystemDLL("shlwapi.dll").NewProc("StrCmpLogicalW")

// The zero value is Explorer's ascending name order.
type BrowseOrder struct {
	By   string
	Desc bool
}

// Keep only the verified metadata, never open handles, while sorting.
type browseChild struct {
	state
	name, ext string
	wide      *uint16
}

func (o BrowseOrder) child(s state, name string) browseChild {
	wide, _ := windows.UTF16PtrFromString(name) // validated Windows leaf
	c := browseChild{state: s, name: name, wide: wide}
	if o.By == "type" && !s.dir() {
		c.ext = strings.ToLower(strings.TrimPrefix(filepath.Ext(name), "."))
	}
	return c
}

func (o BrowseOrder) compare(a, b browseChild) int {
	if a.dir() != b.dir() {
		if a.dir() {
			return -1
		}
		return 1
	}
	var primary int
	switch o.By {
	case "modified":
		primary = cmp.Compare(a.version.MtimeUnixNano, b.version.MtimeUnixNano)
	case "size":
		if !a.dir() {
			primary = cmp.Compare(a.version.Size, b.version.Size)
		}
	case "type":
		primary = cmp.Compare(a.ext, b.ext)
	}
	if primary == 0 {
		n, _, _ := strCmpLogicalW.Call(uintptr(unsafe.Pointer(a.wide)), uintptr(unsafe.Pointer(b.wide)))
		primary = int(int32(n))
		if primary == 0 {
			primary = strings.Compare(a.name, b.name)
		}
		// Secondary name ordering always stays ascending.
		if o.By != "" && o.By != "name" {
			return primary
		}
	}
	if o.Desc {
		return -primary
	}
	return primary
}

func (o BrowseOrder) page(children []browseChild, skip, limit int) ([]browseChild, bool) {
	slices.SortFunc(children, o.compare)
	children = children[min(skip, len(children)):]
	if limit > 0 && len(children) > limit {
		return children[:limit], true
	}
	return children, false
}
