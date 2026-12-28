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

func apkThumbnail(r io.ReaderAt, size int64, limit int) (Preview, error) {
	z, err := apkDirectory(r, size)
	if err != nil {
		return Preview{}, err
	}
	type candidate struct {
		file *zip.File
		rank int
	}
	var icons []candidate
	var manifest bool
	for _, f := range z.File {
		// Never inflate arbitrary resources (DEX files and native libraries
		// can be large). Bound both the input and output of each icon read.
		if f.CompressedSize64 > maxIconBytes || f.UncompressedSize64 > maxIconBytes || !f.Mode().IsRegular() {
			continue
		}
		if f.Name == "AndroidManifest.xml" {
			manifest = true
		} else if rank := iconRank(f.Name); rank > 0 {
			icons = append(icons, candidate{f, rank})
		}
	}
	if !manifest {
		return Preview{}, ErrMedia
	}
	slices.SortStableFunc(icons, func(a, b candidate) int { return b.rank - a.rank })
	// Permit a corrupt top choice without letting an archive force thousands
	// of decompressions. Each read is still checked by the verified handle.
	for _, icon := range icons[:min(len(icons), 8)] {
		src := decodeIcon(icon.file)
		if src == nil {
			continue
		}
		dst := resizeIcon(src, limit)
		var buf bytes.Buffer
		if jpeg.Encode(&buf, dst, &jpeg.Options{Quality: 92}) != nil {
			return Preview{}, ErrMedia
		}
		return Preview{Width: dst.Bounds().Dx(), Height: dst.Bounds().Dy(), Data: crypto.Encode(buf.Bytes())}, nil
	}
	return Preview{}, ErrMedia
}

func iconRank(name string) int {
	rest, ok := strings.CutPrefix(name, "res/")
	dir, file, found := strings.Cut(rest, "/")
	if !ok || !found || strings.ContainsAny(file, "/\\") {
		return 0
	}
	file = strings.ToLower(file)
	ext := path.Ext(file)
	if ext != ".png" && ext != ".jpg" && ext != ".jpeg" {
		return 0
	}
	if !strings.HasPrefix(file, "ic_launcher") && !strings.HasPrefix(file, "ic_app_icon") && !strings.HasPrefix(file, "app_icon") {
		return 0
	}
	// Rank complete, non-round icons above alternatives. Within a class,
	// prefer mipmaps, then Android density, then full icons over layers.
	rank := 1
	switch {
	case strings.Contains(file, "_background"), strings.Contains(file, "_monochrome"):
	case strings.Contains(file, "_round"):
		rank += 1000
	default:
		rank += 2000
	}
	kind, qualifiers, _ := strings.Cut(dir, "-")
	switch kind {
	case "mipmap":
		rank += 100
	case "drawable":
	default:
		return 0
	}
	for q := range strings.SplitSeq(qualifiers, "-") {
		if density := slices.Index([]string{"ldpi", "mdpi", "hdpi", "xhdpi", "xxhdpi", "xxxhdpi"}, q); density >= 0 {
			rank += (density + 1) * 10
			break
		}
	}
	if !strings.Contains(file, "_foreground") {
		rank += 2
	}
	if ext == ".png" {
		rank++
	}
	return rank
}

func decodeIcon(f *zip.File) image.Image {
	stream, err := f.Open()
	if err != nil {
		return nil
	}
	defer stream.Close()
	// Read through EOF to verify the ZIP checksum, even if the image
	// decoder would stop short. Pixel dimensions are a separate limit.
	data, err := io.ReadAll(io.LimitReader(stream, maxIconBytes+1))
	if err != nil || len(data) > maxIconBytes {
		return nil
	}
	cfg, format, err := image.DecodeConfig(bytes.NewReader(data))
	if err != nil || format != "png" && format != "jpeg" ||
		cfg.Width < 1 || cfg.Height < 1 || cfg.Width > maxIconSide || cfg.Height > maxIconSide {
		return nil
	}
	im, _, err := image.Decode(bytes.NewReader(data))
	if err != nil {
		return nil
	}
	return im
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
