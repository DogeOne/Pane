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

	"pane/daemon/internal/files"
)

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
	must(t, jpeg.Encode(&other, image.NewRGBA(image.Rect(0, 0, 24, 24)), nil))
	data := apkFixture(t, map[string][]byte{
		"AndroidManifest.xml":                           []byte("manifest"),
		"res/mipmap-xxxhdpi/ic_launcher.png":            []byte("invalid"),
		"res/mipmap-xxxhdpi/ic_launcher_round.jpg":      other.Bytes(),
		"res/mipmap-xxxhdpi/ic_launcher_background.jpg": other.Bytes(),
		"res/mipmap-xxhdpi-v4/ic_launcher.png":          icon.Bytes(),
		"res/mipmap-xhdpi/ic_launcher.jpeg":             other.Bytes(),
		"res/drawable-xxxhdpi/ic_launcher.jpg":          other.Bytes(),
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

func TestAPKBoundsAndFallback(t *testing.T) {
	var img, tooWide bytes.Buffer
	must(t, jpeg.Encode(&img, image.NewRGBA(image.Rect(0, 0, 48, 48)), nil))
	must(t, png.Encode(&tooWide, image.NewRGBA(image.Rect(0, 0, maxIconSide+1, 1))))
	archive := func(name string, data []byte) []byte {
		return apkFixture(t, map[string][]byte{"AndroidManifest.xml": nil, name: data})
	}
	for _, name := range []string{"res/drawable/ic_app_icon.jpeg", "res/mipmap-hdpi/app_icon.jpg", "res/drawable-v24/ic_launcher_foreground.jpg"} {
		data := archive(name, img.Bytes())
		p, err := apkThumbnail(bytes.NewReader(data), int64(len(data)), 64)
		if err != nil || p.Width != 48 || p.Height != 48 {
			t.Fatal("JPEG fallback", name, err)
		}
	}
	const icon = "res/mipmap/ic_launcher.png"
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
		"unrelated resource":    archive("res/drawable/backdrop.jpg", img.Bytes()),
		"outside resources":     archive("assets/ic_launcher.jpg", img.Bytes()),
		"nested path":           archive("res/mipmap/../ic_launcher.jpg", img.Bytes()),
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
