package media

import (
	"archive/zip"
	"bytes"
	"encoding/binary"
	"image"
	"image/color"
	"image/draw"
	"image/jpeg"
	_ "image/png"
	"io"
	"io/fs"
	"path"
	"slices"
	"strings"

	"pane/daemon/internal/crypto"
)

const (
	maxAPKSize    = 256 << 20
	maxAPKEntries = 4096
	maxIconBytes  = 4 << 20
	maxIconSide   = 2048
)

func zipHeader(r io.ReaderAt) bool {
	var header [4]byte
	_, err := r.ReadAt(header[:], 0)
	return err == nil && string(header[:]) == "PK\x03\x04"
}

// Check the end-of-central-directory record before archive/zip allocates
// its file list. Only single-disk, non-ZIP64 APKs fit these limits. Bound
// the actual directory span too, since the record count can be forged.
func apkDirectory(r io.ReaderAt, size int64) (*zip.Reader, error) {
	const endLen = 22
	if size < endLen || size > maxAPKSize {
		return nil, ErrMedia
	}
	tail := make([]byte, min(size, endLen+65535))
	start := size - int64(len(tail))
	if _, err := r.ReadAt(tail, start); err != nil {
		return nil, ErrMedia
	}
	i := bytes.LastIndex(tail[:len(tail)-endLen+4], []byte("PK\x05\x06"))
	if i < 0 {
		return nil, ErrMedia
	}
	end := tail[i:]
	le := binary.LittleEndian
	entries := le.Uint16(end[10:])
	length, offset := int64(le.Uint32(end[12:])), int64(le.Uint32(end[16:]))
	if le.Uint32(end[4:]) != 0 || entries == 0 || entries > maxAPKEntries || le.Uint16(end[8:]) != entries ||
		length > 2<<20 || offset+length != start+int64(i) || endLen+int(le.Uint16(end[20:])) != len(end) {
		return nil, ErrMedia
	}
	z, err := zip.NewReader(r, size)
	if err != nil || len(z.File) != int(entries) {
		return nil, ErrMedia
	}
	return z, nil
}

// Read through EOF to verify the ZIP checksum. Both sizes are untrusted,
// so enforce the expansion limit on the actual stream as well.
func apkEntry(f *zip.File, limit int) []byte {
	if f == nil || f.CompressedSize64 > uint64(limit) || f.UncompressedSize64 > uint64(limit) {
		return nil
	}
	stream, err := f.Open()
	if err != nil {
		return nil
	}
	defer stream.Close()
	var data bytes.Buffer
	data.Grow(int(f.UncompressedSize64) + bytes.MinRead)
	n, err := data.ReadFrom(io.LimitReader(stream, int64(f.UncompressedSize64)+1))
	if err != nil || uint64(n) != f.UncompressedSize64 {
		return nil
	}
	return data.Bytes()
}

func apkThumbnail(r io.ReaderAt, size int64, limit int) (Preview, error) {
	z, err := apkDirectory(r, size)
	if err != nil {
		return Preview{}, err
	}
	files := make(map[string]*zip.File)
	for _, f := range z.File {
		if !f.Mode().IsRegular() {
			continue
		}
		if files[f.Name] != nil {
			return Preview{}, ErrMedia // ambiguous manifest, table or resource
		}
		files[f.Name] = f
	}
	refs, ok := manifestIcons(apkEntry(files["AndroidManifest.xml"], 4<<20))
	if !ok {
		return Preview{}, ErrMedia
	}

	var table []byte
	attempts := 8
	for _, ref := range refs {
		// A file shared by multiple configurations only consumes one attempt.
		densities := make(map[*zip.File]uint16)
		var icons []*zip.File
		add := func(name string, density uint16) {
			f := files[name]
			if f == nil || !strings.HasPrefix(name, "res/") || !fs.ValidPath(name) || strings.ContainsAny(name, "\\\x00") {
				return
			}
			switch strings.ToLower(path.Ext(name)) {
			case ".png", ".jpg", ".jpeg":
				if _, seen := densities[f]; !seen {
					icons = append(icons, f)
				}
				densities[f] = max(density, densities[f])
			}
		}
		if ref.id != 0 {
			if table == nil {
				table = apkEntry(files["resources.arsc"], 16<<20)
			}
			if !resourcePaths(table, ref.id, add) {
				return Preview{}, ErrMedia
			}
		} else {
			add(ref.path, 0)
		}
		// Try high densities first within the shared decoding budget, but
		// compare real image dimensions and discard corrupt variants.
		slices.SortStableFunc(icons, func(a, b *zip.File) int {
			return int(densities[b]) - int(densities[a])
		})
		var best image.Image
		bestArea := 0
		for _, icon := range icons[:min(len(icons), attempts)] {
			attempts--
			data := apkEntry(icon, maxIconBytes)
			cfg, format, err := image.DecodeConfig(bytes.NewReader(data))
			if err != nil || format != "png" && format != "jpeg" ||
				cfg.Width < 1 || cfg.Height < 1 || cfg.Width > maxIconSide || cfg.Height > maxIconSide ||
				cfg.Width*cfg.Height <= bestArea {
				continue
			}
			if im, _, err := image.Decode(bytes.NewReader(data)); err == nil {
				best, bestArea = im, cfg.Width*cfg.Height
			}
		}
		if best == nil {
			continue
		}
		dst := resizeIcon(best, limit)
		var buf bytes.Buffer
		if jpeg.Encode(&buf, dst, &jpeg.Options{Quality: 92}) != nil {
			return Preview{}, ErrMedia
		}
		return Preview{Width: dst.Bounds().Dx(), Height: dst.Bounds().Dy(), Data: crypto.Encode(buf.Bytes())}, nil
	}
	return Preview{}, ErrMedia
}

func resizeIcon(src image.Image, limit int) *image.RGBA {
	sw, sh := src.Bounds().Dx(), src.Bounds().Dy()
	flat := image.NewRGBA(image.Rect(0, 0, sw, sh))
	draw.Draw(flat, flat.Bounds(), image.White, image.Point{}, draw.Src)
	draw.Draw(flat, flat.Bounds(), src, src.Bounds().Min, draw.Over)
	side := max(sw, sh)
	if side <= limit {
		return flat
	}
	w, h := max(1, (sw*limit+side/2)/side), max(1, (sh*limit+side/2)/side)
	dst := image.NewRGBA(image.Rect(0, 0, w, h))
	// Area average in integer subpixels. A destination pixel spans sw*sh
	// units, a source pixel w*h. Include partially covered edge pixels.
	area := sw * sh
	for y := range h {
		top, bottom := y*sh, (y+1)*sh
		for x := range w {
			left, right := x*sw, (x+1)*sw
			r, g, b := area/2, area/2, area/2
			for sy := top / h; sy*h < bottom; sy++ {
				dy := min(bottom, (sy+1)*h) - max(top, sy*h)
				for sx := left / w; sx*w < right; sx++ {
					weight := dy * (min(right, (sx+1)*w) - max(left, sx*w))
					c := flat.RGBAAt(sx, sy)
					r += int(c.R) * weight
					g += int(c.G) * weight
					b += int(c.B) * weight
				}
			}
			dst.SetRGBA(x, y, color.RGBA{uint8(r / area), uint8(g / area), uint8(b / area), 255})
		}
	}
	return dst
}
