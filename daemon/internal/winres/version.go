package winres

import (
	"fmt"
	"strconv"
	"strings"
	"unicode/utf16"
)

type Metadata struct {
	Version, Description, InternalName, OriginalFilename string
}

func wide(s string) []byte {
	var b []byte
	for _, c := range utf16.Encode([]rune(s + "\x00")) {
		b = le.AppendUint16(b, c)
	}
	return b
}

func align(b []byte) []byte {
	for len(b)%4 != 0 {
		b = append(b, 0)
	}
	return b
}

// VS_VERSIONINFO lengths count bytes except for text values (UTF-16 units).
// Each nested block begins on a DWORD boundary.
func block(key string, text bool, value []byte, children ...[]byte) []byte {
	b := make([]byte, 6)
	n := len(value)
	if text {
		n /= 2
		b[4] = 1
	}
	le.PutUint16(b[2:], uint16(n))
	b = append(align(append(b, wide(key)...)), value...)
	for _, child := range children {
		b = append(align(b), child...)
	}
	le.PutUint16(b, uint16(len(b)))
	return b
}

func versionInfo(m Metadata) ([]byte, error) {
	core, _, _ := strings.Cut(m.Version, "-")
	parts := strings.Split(core, ".")
	if len(parts) < 3 || len(parts) > 4 {
		return nil, fmt.Errorf("invalid Windows version %q", m.Version)
	}
	var v [4]uint32
	for i, part := range parts {
		n, err := strconv.ParseUint(part, 10, 16)
		if err != nil {
			return nil, err
		}
		v[i] = uint32(n)
	}
	ms, ls := v[0]<<16|v[1], v[2]<<16|v[3]
	var fixed []byte
	// Signature, structure version, file/product versions, flag mask, flags,
	// VOS_NT_WINDOWS32, VFT_APP, subtype and date.
	for _, n := range []uint32{0xfeef04bd, 0x10000, ms, ls, ms, ls, 0x3f, 0, 0x40004, 1, 0, 0, 0} {
		fixed = le.AppendUint32(fixed, n)
	}
	var fields [][]byte
	for _, f := range [][2]string{
		{"CompanyName", "DogeOne"}, {"FileDescription", m.Description},
		{"FileVersion", fmt.Sprintf("%d.%d.%d.%d", v[0], v[1], v[2], v[3])},
		{"InternalName", m.InternalName}, {"LegalCopyright", "Copyright (c) DogeOne"},
		{"OriginalFilename", m.OriginalFilename}, {"ProductName", "Pane"}, {"ProductVersion", m.Version},
	} {
		if f[1] == "" || strings.ContainsRune(f[1], 0) || len(f[1]) > 4096 {
			return nil, fmt.Errorf("invalid %s", f[0])
		}
		fields = append(fields, block(f[0], true, wide(f[1])))
	}
	table := block("040904B0", true, nil, fields...)
	stringsInfo := block("StringFileInfo", true, nil, table)
	vars := block("VarFileInfo", true, nil, block("Translation", false, []byte{9, 4, 0xb0, 4}))
	return block("VS_VERSION_INFO", false, fixed, stringsInfo, vars), nil
}
