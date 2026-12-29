// Package winres generates deterministic Windows amd64 COFF resources.
package winres

import (
	"bytes"
	"debug/pe"
	_ "embed"
	"encoding/binary"
	"errors"
	"image/png"
)

//go:embed app.manifest
var manifest []byte

var le = binary.LittleEndian

func icons(ico []byte) ([][]byte, []byte, error) {
	bad := errors.New("invalid PNG icon directory")
	if len(ico) < 6 || le.Uint32(ico) != 65536 {
		return nil, nil, bad
	}
	n := int(le.Uint16(ico[4:]))
	if n == 0 || n > 256 || len(ico) < 6+16*n {
		return nil, nil, bad
	}
	group := bytes.Clone(ico[:6])
	images := make([][]byte, n)
	for i := range n {
		e := ico[6+16*i:]
		start, size := uint64(le.Uint32(e[12:])), uint64(le.Uint32(e[8:]))
		if start+size > uint64(len(ico)) {
			return nil, nil, bad
		}
		images[i] = ico[start : start+size]
		cfg, err := png.DecodeConfig(bytes.NewReader(images[i]))
		if err != nil || cfg.Width > 256 || cfg.Height > 256 || byte(cfg.Width) != e[0] || byte(cfg.Height) != e[1] {
			return nil, nil, bad
		}
		group = append(group, e[:12]...)
		group = le.AppendUint16(group, uint16(i+1))
	}
	return images, group, nil
}

// Generate uses the same split as Microsoft's resource compiler. The linker
// resolves each directory RVA against the beginning of .rsrc$02.
func Generate(ico []byte, m Metadata) ([]byte, error) {
	images, group, err := icons(ico)
	if err != nil {
		return nil, err
	}
	info, err := versionInfo(m)
	if err != nil {
		return nil, err
	}
	types := []struct {
		id    uint32
		items [][]byte
	}{
		{3, images}, {14, [][]byte{group}}, {16, [][]byte{info}}, {24, [][]byte{manifest}},
	}
	var dir, data []byte
	var relocs []pe.Reloc
	// IMAGE_RESOURCE_DIRECTORY followed by numeric ID entries in ascending order.
	directory := func(n int) uint32 {
		off := len(dir)
		dir = append(dir, make([]byte, 16+8*n)...)
		le.PutUint16(dir[off+14:], uint16(n))
		return uint32(off)
	}
	entry := func(parent uint32, i int, id, offset uint32) {
		e := dir[int(parent)+16+8*i:]
		le.PutUint32(e, id)
		le.PutUint32(e[4:], offset)
	}
	const subdir = 1 << 31
	root := directory(len(types))
	for i, typ := range types {
		ids := directory(len(typ.items))
		entry(root, i, typ.id, subdir|ids)
		for j, payload := range typ.items {
			lang := directory(1)
			entry(ids, j, uint32(j+1), subdir|lang)
			off := uint32(len(dir))
			entry(lang, 0, 0x409, off)
			relocs = append(relocs, pe.Reloc{VirtualAddress: off, SymbolTableIndex: 0, Type: 3}) // IMAGE_REL_AMD64_ADDR32NB
			dir = le.AppendUint32(dir, uint32(len(data)))
			dir = le.AppendUint32(dir, uint32(len(payload)))
			dir = le.AppendUint32(dir, 0) // CodePage
			dir = le.AppendUint32(dir, 0)
			data = align(append(data, payload...))
		}
	}
	var out bytes.Buffer
	write := func(v any) {
		if err := binary.Write(&out, le, v); err != nil {
			panic(err)
		}
	} // fixed-size COFF records
	const start = 20 + 2*40 // file header and two section headers
	dataOff := uint32(start + len(dir))
	relocOff := dataOff + uint32(len(data))
	const flags = pe.IMAGE_SCN_CNT_INITIALIZED_DATA | pe.IMAGE_SCN_MEM_READ | 0x00300000 // align 4
	write(pe.FileHeader{Machine: pe.IMAGE_FILE_MACHINE_AMD64, NumberOfSections: 2, PointerToSymbolTable: relocOff + uint32(10*len(relocs)), NumberOfSymbols: 1})
	write(pe.SectionHeader32{Name: [8]byte([]byte(".rsrc$01")), SizeOfRawData: uint32(len(dir)), PointerToRawData: start, PointerToRelocations: relocOff, NumberOfRelocations: uint16(len(relocs)), Characteristics: flags})
	name := [8]byte([]byte(".rsrc$02"))
	write(pe.SectionHeader32{Name: name, SizeOfRawData: uint32(len(data)), PointerToRawData: dataOff, Characteristics: flags})
	out.Write(dir)
	out.Write(data)
	write(relocs)
	write(pe.COFFSymbol{Name: name, SectionNumber: 2, StorageClass: 3}) // static section symbol
	write(uint32(4))                                                    // empty string table
	return out.Bytes(), nil
}
