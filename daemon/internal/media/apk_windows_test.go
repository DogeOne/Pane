package media

import (
	"archive/zip"
	"bytes"
	"encoding/binary"
	"errors"
	"image"
	"image/color"
	"image/jpeg"
	"image/png"
	"os"
	"path/filepath"
	"testing"
	"unicode/utf16"

	"pane/daemon/internal/files"
)

// testdata/apk holds just the compiled metadata from resource-only AAPT2
// packages (SDK 37, Build Tools 36). The application names the corresponding
// mipmap. "short" uses optimize --shorten-resource-paths, "compact" uses
// --force-sparse-encoding, and "fallback" also declares android:roundIcon.
// Supply the actual pixels per test to distinguish variants and decoys.
func apkMetadata(t *testing.T, name string) []byte {
	t.Helper()
	b, err := os.ReadFile(filepath.Join("testdata", "apk", name))
	must(t, err)
	return b
}

func apkFixture(t *testing.T, entries map[string][]byte) []byte {
	t.Helper()
	var buf bytes.Buffer
	z := zip.NewWriter(&buf)
	for name, data := range entries {
		w, err := z.Create(name)
		must(t, err)
		_, err = w.Write(data)
		must(t, err)
	}
	must(t, z.Close())
	return buf.Bytes()
}

func TestAPKThumbnailSelectionAndCache(t *testing.T) {
	var icon, other bytes.Buffer
	im := image.NewNRGBA(image.Rect(0, 0, 193, 97))
	for y := range 97 {
		for x := range 193 {
			if x%2 == 0 {
				im.SetNRGBA(x, y, color.NRGBA{R: 255, A: 255})
			}
		}
	}
	must(t, png.Encode(&icon, im))
	must(t, png.Encode(&other, image.NewRGBA(image.Rect(0, 0, 24, 24))))
	data := apkFixture(t, map[string][]byte{
		"AndroidManifest.xml":                   apkMetadata(t, "ic_launcher.axml"),
		"resources.arsc":                        apkMetadata(t, "ic_launcher.arsc"),
		"res/mipmap-mdpi-v4/ic_launcher.png":    other.Bytes(),
		"res/mipmap-xxxhdpi-v4/ic_launcher.png": icon.Bytes(),
	})
	b := newBench(t, func(t *testing.T, root string) string {
		must(t, os.WriteFile(filepath.Join(root, "app.bin"), data, 0600))
		return "app.bin"
	}, Config{})
	req := ThumbnailRequest{Source: b.src, MaxSize: 64}
	got, err := b.Thumbnail(t.Context(), req)
	must(t, err)
	scaled := checkJPEG(t, got, 64, 32)
	// Each pixel averages three red/transparent stripes on white.
	r, g, blue, _ := scaled.At(25, 16).RGBA()
	if r < 57000 || g < 16000 || g > 50000 || blue < 16000 || blue > 50000 {
		t.Fatalf("aliasing or alpha error: %d %d %d", r, g, blue)
	}
	if len(b.audit.pids) != 0 || len(b.audit.addrs) != 0 || len(b.engine.thumbnails.index) != 1 {
		t.Fatal("expected a cached thumbnail without a decoder process or feeder")
	}
	b.engine.registry.BlockDevice("phone")
	if _, err := b.Thumbnail(t.Context(), req); !errors.Is(err, files.AccessDenied) {
		t.Fatal("blocked device used cache", err)
	}
}

func TestAPKDeclaredResources(t *testing.T) {
	pngBytes := func(side int) []byte {
		var buf bytes.Buffer
		must(t, png.Encode(&buf, image.NewRGBA(image.Rect(0, 0, side, side))))
		return buf.Bytes()
	}
	small, large, decoy := pngBytes(48), pngBytes(192), pngBytes(384)
	for _, tc := range []struct {
		name, manifest, table string
		files                 map[string][]byte
	}{
		{"custom", "ic_launcher_blue", "ic_launcher", map[string][]byte{
			"res/mipmap-xxxhdpi-v4/ic_launcher_blue.png": large,
			"res/mipmap-xxxhdpi-v4/ic_launcher.png":      decoy,
		}},
		{"sparse", "ic_launcher_blue", "compact", map[string][]byte{
			"res/mipmap-mdpi-v4/ic_launcher_blue.png":    large,
			"res/mipmap-xxxhdpi-v4/ic_launcher_blue.png": small,
		}},
		{"corrupt high density", "ic_launcher", "ic_launcher", map[string][]byte{
			"res/mipmap-mdpi-v4/ic_launcher.png":    large,
			"res/mipmap-xxxhdpi-v4/ic_launcher.png": []byte("invalid"),
		}},
		{"round fallback", "fallback", "fallback", map[string][]byte{
			"res/mipmap-xxxhdpi-v4/round.png":         large,
			"res/drawable/ic_launcher_background.png": decoy,
		}},
		{"shortened", "ic_launcher", "short", map[string][]byte{
			"res/o-.png": large, "res/9w.png": small, "res/-c.png": decoy,
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			tc.files["AndroidManifest.xml"] = apkMetadata(t, tc.manifest+".axml")
			tc.files["resources.arsc"] = apkMetadata(t, tc.table+".arsc")
			data := apkFixture(t, tc.files)
			p, err := apkThumbnail(bytes.NewReader(data), int64(len(data)), 512)
			if err != nil || p.Width != 192 || p.Height != 192 {
				t.Fatalf("got %dx%d, err=%v", p.Width, p.Height, err)
			}
		})
	}
}

func TestAPKRejectsMalformedMetadata(t *testing.T) {
	manifest, table := apkMetadata(t, "ic_launcher.axml"), apkMetadata(t, "ic_launcher.arsc")
	mutate := func(src []byte, offset int, value uint32) []byte {
		b := bytes.Clone(src)
		binary.LittleEndian.PutUint32(b[offset:], value)
		return b
	}
	for name, data := range map[string][]byte{
		"pool count":             mutate(manifest, 16, 0xffffffff),
		"invalid string":         mutate(manifest, 8+28+5*4, 0xfffffffe),
		"attribute stride":       mutate(manifest, 0x2c4, 20),
		"unterminated tree":      mutate(manifest[:0x2e4], 4, 0x2e4),
		"unterminated namespace": mutate(manifest[:0x314], 4, 0x314),
	} {
		if _, ok := manifestIcons(data); ok {
			t.Errorf("accepted manifest with %s", name)
		}
	}
	// First mipmap configuration in the linked table has 32-bit offsets.
	const config = 0x3e0
	for name, data := range map[string][]byte{
		"global pool length": mutate(table, 16, 0xfffffffc),
		"pool offset":        mutate(table, 12+20, 0xfffffffc),
		"zero chunk":         mutate(table, config+4, 0),
		"entry count":        mutate(table, config+12, 0xffffffff),
		"entry start":        mutate(table, config+16, 0xfffffffc),
		"entry offset":       mutate(table, config+84+4, 0xfffffffc),
		"string index":       mutate(table, config+100+12, 0xfffffffe),
	} {
		if resourcePaths(data, 0x7f020001, func(string, uint16) {}) {
			t.Errorf("accepted table with malformed %s", name)
		}
	}
}

func TestAPKCompactAndShortOffsets(t *testing.T) {
	// Two 16-bit offsets, then a compact entry with TYPE_STRING in flags.
	buf := make([]byte, 36)
	buf[9], buf[12], buf[16], buf[20] = 2, 2, 28, 4
	buf[24], buf[25] = 0xff, 0xff
	buf[30], buf[31], buf[32] = 8, typeString, 7
	c := resChunk{kind: resType, header: 24, data: buf}
	if idx, ok := resourceString(c, 0); !ok || idx != noEntry {
		t.Fatal("missing entry", idx, ok)
	}
	if idx, ok := resourceString(c, 1); !ok || idx != 7 {
		t.Fatal("compact entry", idx, ok)
	}
}

// Reuse a string slot in the compiled fixture for a TYPE_STRING path.
// AAPT2 normally emits a TYPE_REFERENCE for android:icon.
func directManifest(t *testing.T, path string) []byte {
	t.Helper()
	data := apkMetadata(t, "ic_launcher.axml")
	const value = 0x2dc // Res_value of the application icon
	const slot = 11     // final UTF-16 string in the fixture
	pool := data[8:]
	index := le32(pool[20:]) + le32(pool[28+slot*4:])
	units := utf16.Encode([]rune(path))
	if len(units) > int(le16(pool[index:])) {
		t.Fatal("path too long for fixture")
	}
	binary.LittleEndian.PutUint16(pool[index:], uint16(len(units)))
	for i, u := range append(units, 0) {
		binary.LittleEndian.PutUint16(pool[int(index)+2+i*2:], u)
	}
	data[value+3] = typeString
	binary.LittleEndian.PutUint32(data[value+4:], slot)
	return data
}

func TestAPKBoundsAndFallback(t *testing.T) {
	var img, tooWide bytes.Buffer
	must(t, jpeg.Encode(&img, image.NewRGBA(image.Rect(0, 0, 48, 48)), nil))
	must(t, png.Encode(&tooWide, image.NewRGBA(image.Rect(0, 0, maxIconSide+1, 1))))
	archive := func(name string, data []byte) []byte {
		return apkFixture(t, map[string][]byte{"AndroidManifest.xml": directManifest(t, name), name: data})
	}
	for _, name := range []string{"res/app.jpeg", "res/icon.jpg"} {
		data := archive(name, img.Bytes())
		p, err := apkThumbnail(bytes.NewReader(data), int64(len(data)), 64)
		if err != nil || p.Width != 48 || p.Height != 48 {
			t.Fatal("JPEG fallback", name, err)
		}
	}
	const icon = "res/icon.png"
	tooMany := archive(icon, img.Bytes())
	end := tooMany[len(tooMany)-22:]
	binary.LittleEndian.PutUint16(end[8:], maxAPKEntries+1)
	binary.LittleEndian.PutUint16(end[10:], maxAPKEntries+1)
	huge := make([]byte, maxIconBytes+1)
	copy(huge, img.Bytes())
	for name, data := range map[string][]byte{
		"excessive entry count": tooMany,
		"large icon":            archive(icon, huge),
		"oversized dimensions":  archive(icon, tooWide.Bytes()),
		"unrelated resource":    apkFixture(t, map[string][]byte{"AndroidManifest.xml": directManifest(t, icon), "res/ic_launcher.jpg": img.Bytes()}),
		"outside resources":     archive("assets/app.jpg", img.Bytes()),
		"nested path":           archive("res/../app.jpg", img.Bytes()),
		"truncated":             []byte("PK\x03\x04"),
	} {
		if _, err := apkThumbnail(bytes.NewReader(data), int64(len(data)), 64); err != ErrMedia {
			t.Errorf("%s accepted, err=%v", name, err)
		}
	}
	if _, err := apkThumbnail(nil, maxAPKSize+1, 64); err != ErrMedia {
		t.Fatal("oversize archive was read")
	}
}
