package media

import (
	"container/list"
	"sync"

	"pane/daemon/internal/files"
)

// Cache only the rendition. Opaque IDs belong to individual grants and
// must always come from the current, independently verified request.
type previewKey struct {
	version        files.FileVersion
	changeTime     int64
	thumbnailSize  int
	width, count   int
	hasWindow      bool
	startMs, endMs int64
}

type cachedPreview struct {
	key   previewKey
	value Preview
}

type previewCache struct {
	mu                          sync.Mutex
	maxEntries, maxBytes, bytes int
	lru                         list.List
	index                       map[previewKey]*list.Element
}

func newPreviewCache(entries, bytes int) *previewCache {
	return &previewCache{maxEntries: entries, maxBytes: bytes, index: make(map[previewKey]*list.Element)}
}

func (c *previewCache) get(key previewKey) (Preview, bool) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if el := c.index[key]; el != nil {
		c.lru.MoveToFront(el)
		return el.Value.(cachedPreview).value, true
	}
	return Preview{}, false
}

func (c *previewCache) put(key previewKey, v Preview) {
	if len(v.Data) > c.maxBytes {
		return
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	if existing := c.index[key]; existing != nil {
		c.lru.MoveToFront(existing)
		return
	}
	c.index[key] = c.lru.PushFront(cachedPreview{key, v})
	c.bytes += len(v.Data)
	for c.bytes > c.maxBytes || c.lru.Len() > c.maxEntries {
		evict := c.lru.Remove(c.lru.Back()).(cachedPreview)
		delete(c.index, evict.key)
		c.bytes -= len(evict.value.Data)
	}
}
