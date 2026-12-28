package media

import (
	"encoding/binary"
	"unicode/utf16"
	"unicode/utf8"
)

// Android's binary XML and resource tables use the same little-endian
// ResChunk_header and ResStringPool formats. Keep all offsets relative to
// the containing chunk, and check sizes before converting them to int.
const (
	resStringPool = 0x0001
	resTable      = 0x0002
	resXML        = 0x0003
	resXMLMap     = 0x0180
	resPackage    = 0x0200
	resType       = 0x0201
	typeReference = 0x01
	typeString    = 0x03
)

func le16(b []byte) uint16 { return binary.LittleEndian.Uint16(b) }
func le32(b []byte) uint32 { return binary.LittleEndian.Uint32(b) }

type resChunk struct {
	kind   uint16
	header int
	data   []byte
}

func nextChunk(b []byte) (resChunk, bool) {
	if len(b) < 8 {
		return resChunk{}, false
	}
	h, n := le16(b[2:]), le32(b[4:])
	if h < 8 || h%4 != 0 || uint32(h) > n || n > uint32(len(b)) || n%4 != 0 {
		return resChunk{}, false
	}
	return resChunk{le16(b), int(h), b[:n]}, true
}

func (c resChunk) body() []byte { return c.data[c.header:] }

type stringPool struct {
	offsets, data []byte
	utf8          bool
}

func readPool(c resChunk) (stringPool, bool) {
	if c.kind != resStringPool || c.header < 28 {
		return stringPool{}, false
	}
	n, styles := le32(c.data[8:]), le32(c.data[12:])
	start, end := le32(c.data[20:]), le32(c.data[24:])
	if end == 0 {
		end = uint32(len(c.data))
	}
	if end > uint32(len(c.data)) || start > end || start < uint32(c.header) ||
		uint64(n)+uint64(styles) > uint64(start-uint32(c.header))/4 {
		return stringPool{}, false
	}
	return stringPool{c.body()[:4*n], c.data[start:end], le32(c.data[16:])&0x100 != 0}, true
}

// A UTF-8 pool prefixes each string with two variable-width lengths,
// first in UTF-16 code units and then in bytes.
func poolLength(b []byte) (int, []byte) {
	if len(b) == 0 {
		return -1, nil
	}
	if b[0] < 128 {
		return int(b[0]), b[1:]
	}
	if len(b) < 2 {
		return -1, nil
	}
	return int(b[0]&127)<<8 | int(b[1]), b[2:]
}

// Only element names and resource paths need to be materialized. Long
// strings (including extended-length UTF-16) are never valid candidates.
func (p stringPool) text(index uint32) string {
	if index >= uint32(len(p.offsets)/4) {
		return ""
	}
	offset := le32(p.offsets[index*4:])
	if offset >= uint32(len(p.data)) {
		return ""
	}
	b := p.data[offset:]
	if p.utf8 {
		units, b := poolLength(b)
		n, b := poolLength(b)
		if units < 1 || n < 1 || n > 1024 || n >= len(b) || b[n] != 0 || !utf8.Valid(b[:n]) {
			return ""
		}
		return string(b[:n])
	}
	if len(b) < 4 {
		return ""
	}
	n := int(le16(b))
	if n > 1024 || n*2+4 > len(b) || le16(b[2+n*2:]) != 0 {
		return ""
	}
	units := make([]uint16, n)
	for i := range units {
		units[i] = le16(b[2+i*2:])
	}
	return string(utf16.Decode(units))
}

type iconRef struct {
	id   uint32
	path string
}

// Parse the whole tree, including closing tags, so a truncated manifest
// cannot succeed just because it contains an application start element.
func manifestIcons(data []byte) ([2]iconRef, bool) {
	var refs [2]iconRef // android:icon, then android:roundIcon
	root, ok := nextChunk(data)
	if !ok || root.kind != resXML || len(root.data) != len(data) {
		return refs, false
	}
	b := root.body()
	stringsChunk, ok := nextChunk(b)
	pool, valid := readPool(stringsChunk)
	if !ok || !valid {
		return refs, false
	}
	b = b[len(stringsChunk.data):]
	ids, ok := nextChunk(b)
	if !ok || ids.kind != resXMLMap || len(ids.body())%4 != 0 || len(ids.body()) > len(pool.offsets) {
		return refs, false
	}
	var stack, namespaces []uint32
	var manifest, application bool
	for b = b[len(ids.data):]; len(b) != 0; {
		node, ok := nextChunk(b)
		if !ok || node.header < 16 || len(node.body()) < 8 {
			return refs, false
		}
		b = b[len(node.data):]
		body := node.body()
		name := le32(body[4:])
		switch node.kind {
		case 0x0100: // namespace start
			if len(namespaces) >= 128 || name >= uint32(len(pool.offsets)/4) {
				return refs, false
			}
			namespaces = append(namespaces, name)
			continue
		case 0x0101: // namespace end
			if len(namespaces) == 0 || namespaces[len(namespaces)-1] != name {
				return refs, false
			}
			namespaces = namespaces[:len(namespaces)-1]
			continue
		case 0x0104: // CDATA
			if len(body) < 12 || len(stack) == 0 {
				return refs, false
			}
			continue
		case 0x0103: // end element
			if len(stack) == 0 || stack[len(stack)-1] != name {
				return refs, false
			}
			stack = stack[:len(stack)-1]
			continue
		case 0x0102: // start element
		default:
			return refs, false
		}
		if len(stack) >= 128 || len(body) < 20 || name >= uint32(len(pool.offsets)/4) {
			return refs, false
		}
		start, stride, count := int(le16(body[8:])), int(le16(body[10:])), int(le16(body[12:]))
		if start < 20 || stride < 20 || start > len(body) || count > (len(body)-start)/stride {
			return refs, false
		}
		stack = append(stack, name)
		if len(stack) == 1 {
			if manifest || pool.text(name) != "manifest" {
				return refs, false
			}
			manifest = true
		}
		if len(stack) != 2 || pool.text(name) != "application" {
			continue
		}
		if application {
			return refs, false
		}
		application = true
		for i := range count {
			attr := body[start+i*stride:]
			idx := le32(attr[4:])
			if idx >= uint32(len(ids.body())/4) {
				continue
			}
			var slot int
			switch le32(ids.body()[idx*4:]) {
			case 0x01010002:
				slot = 0
			case 0x0101052c:
				slot = 1
			default:
				continue
			}
			if le16(attr[12:]) != 8 || refs[slot] != (iconRef{}) {
				return refs, false
			}
			value := le32(attr[16:])
			switch attr[15] {
			case typeReference:
				refs[slot].id = value
			case typeString:
				refs[slot].path = pool.text(value)
			}
		}
	}
	return refs, application && len(stack) == 0 && len(namespaces) == 0
}

// A resource ID is 0xPPTTEEEE. Read the exact package, type and entry in
// every configuration. XML layers and unrelated resources are never followed.
func resourcePaths(data []byte, id uint32, add func(string, uint16)) bool {
	table, ok := nextChunk(data)
	if !ok || table.kind != resTable || table.header < 12 || len(table.data) != len(data) {
		return false
	}
	b := table.body()
	global, ok := nextChunk(b)
	pool, valid := readPool(global)
	if !ok || !valid {
		return false
	}
	var packages uint32
	var variants int
	for b = b[len(global.data):]; len(b) > 0; {
		pkg, ok := nextChunk(b)
		if !ok {
			return false
		}
		b = b[len(pkg.data):]
		if pkg.kind != resPackage {
			continue
		}
		packages++
		if pkg.header < 284 {
			return false
		}
		if le32(pkg.data[8:]) != id>>24 {
			continue
		}
		var typeOffset uint32
		if pkg.header >= 288 {
			typeOffset = le32(pkg.data[284:])
			if typeOffset > 255 {
				return false
			}
		}
		for chunks := pkg.body(); len(chunks) > 0; {
			c, ok := nextChunk(chunks)
			if !ok {
				return false
			}
			chunks = chunks[len(c.data):]
			if c.kind != resType {
				continue
			}
			if c.header < 24 || le32(c.data[20:]) < 4 || le32(c.data[20:]) > uint32(c.header-20) {
				return false
			}
			if uint32(c.data[8])+typeOffset != (id>>16)&255 {
				continue
			}
			index, ok := resourceString(c, uint16(id))
			if !ok {
				return false
			}
			if index != noEntry {
				// Limit repeated work even when many configurations point
				// at the same long string in a small table.
				variants++
				if variants > maxAPKEntries {
					return false
				}
				var density uint16
				if c.header >= 36 {
					density = le16(c.data[34:])
				}
				name := pool.text(index)
				if name == "" {
					return false
				}
				add(name, density)
			}
		}
	}
	return packages == le32(table.data[8:])
}

const noEntry = 0xffffffff

// ResTable_type supports dense byte offsets, 16-bit word offsets and
// sparse (entry index, word offset) pairs. Missing configurations are normal.
func resourceString(c resChunk, entry uint16) (uint32, bool) {
	count, start := le32(c.data[12:]), le32(c.data[16:])
	if count > 1<<16 || start%4 != 0 || start < uint32(c.header) || start > uint32(len(c.data)) {
		return 0, false
	}
	offsets := c.data[c.header:start]
	var offset uint32 = noEntry
	i := uint32(entry)
	switch c.data[9] {
	case 0:
		if count > uint32(len(offsets)/4) {
			return 0, false
		}
		if i < count {
			offset = le32(offsets[i*4:])
		}
	case 1:
		if count > uint32(len(offsets)/4) {
			return 0, false
		}
		for j := range count {
			if le16(offsets[j*4:]) == entry {
				offset = uint32(le16(offsets[j*4+2:])) * 4
				break
			}
		}
	case 2:
		if count > uint32(len(offsets)/2) {
			return 0, false
		}
		if i < count {
			if words := le16(offsets[i*2:]); words != 0xffff {
				offset = uint32(words) * 4
			}
		}
	default:
		return 0, false
	}
	if offset == noEntry {
		return noEntry, true
	}
	entries := c.data[start:]
	if offset%4 != 0 || offset > uint32(len(entries)) || len(entries[offset:]) < 8 {
		return 0, false
	}
	e := entries[offset:]
	flags := le16(e[2:])
	if flags&1 != 0 { // complex value
		return noEntry, true
	}
	if flags&8 != 0 { // compact entry packs the data type into the flags
		if e[3] == typeString {
			return le32(e[4:]), true
		}
		return noEntry, true
	}
	header := int(le16(e))
	if header < 8 || header > len(e)-8 || le16(e[header:]) != 8 {
		return 0, false
	}
	if e[header+3] != typeString {
		return noEntry, true
	}
	return le32(e[header+4:]), true
}
