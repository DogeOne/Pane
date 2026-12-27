package media

import (
	"bytes"
	"encoding/binary"
	"errors"
	"os"
	"path/filepath"
	"testing"
)

// An original 64x16 solid white PGS object on a black canvas, visible
// between seconds 1 and 3. No font files or external media assets.
func bitmapFixture(t *testing.T, dir string) string {
	var sup bytes.Buffer
	record := func(pts uint32, kind byte, data ...byte) {
		sup.WriteString("PG")
		binary.Write(&sup, be, pts)
		binary.Write(&sup, be, uint32(0))
		sup.WriteByte(kind)
		binary.Write(&sup, be, uint16(len(data)))
		sup.Write(data)
	}
	record(90000, 0x16, 1, 64, 0, 180, 0x10, 0, 1, 0x80, 0, 0, 1, 0, 0, 0, 0, 0, 120, 0, 120)
	record(90000, 0x17, 1, 0, 0, 120, 0, 120, 0, 64, 0, 16)
	record(90000, 0x14, 0, 0, 1, 235, 128, 128, 255)
	runs := bytes.Repeat([]byte{0, 0xc0, 64, 1, 0, 0}, 16)
	record(90000, 0x15, append([]byte{0, 0, 0, 0xc0, 0, 0, byte(len(runs) + 4), 0, 64, 0, 16}, runs...)...)
	record(90000, 0x80)
	record(270000, 0x16, 1, 64, 0, 180, 0x10, 0, 2, 0, 0, 0, 0)
	record(270000, 0x80)
	path := filepath.Join(dir, "overlay.sup")
	must(t, os.WriteFile(path, sup.Bytes(), 0600))
	tool(t, "ffmpeg", "-f", "lavfi", "-i", "color=c=black:size=320x180:rate=30:duration=5",
		"-f", "lavfi", "-i", "sine=frequency=440:duration=5", "-itsoffset", "1", "-i", path,
		"-map", "0:v", "-map", "1:a", "-map", "2:s", "-c:v", "libx264", "-preset", "ultrafast", "-g", "30",
		"-c:a", "pcm_s16le", "-c:s", "copy", filepath.Join(dir, "pgs.mkv"))
	return "pgs.mkv"
}

func TestBitmapBurn(t *testing.T) {
	b := newBench(t, bitmapFixture, Config{DisableHardware: true})
	if data, err := b.Text(t.Context(), b.src, "2"); !errors.Is(err, ErrTrack) || len(data) > 0 {
		t.Fatal("bitmap offered as text")
	}
	req := request(b.src, 0)
	req.Mode, req.Quality, req.SubtitleTrack = "audio_only", "original", "2"
	init := call[FMP4Segment](t, b.Peer, req)
	if b.lookup("player", init.SessionID).encoder != "libx264" {
		t.Fatal("bitmap burn did not force video encode")
	}
	output := decode(t, init.Data)
	for n := int64(1); ; n++ {
		part := call[FMP4Segment](t, b.Peer, FMP4Get{"fmp4_get", init.SessionID, n})
		output = append(output, decode(t, part.Data)...)
		if part.Last {
			break
		}
	}
	path := filepath.Join(t.TempDir(), "burn.mp4")
	must(t, os.WriteFile(path, output, 0600))
	pixels := tool(t, "ffmpeg", "-i", path, "-vf", "select='eq(n,15)+eq(n,60)+eq(n,120)',crop=32:8:122:122,scale=1:1,format=gray", "-an", "-fps_mode", "passthrough", "-f", "rawvideo", "pipe:1")
	if len(pixels) != 3 || pixels[0] > 10 || pixels[1] < 245 || pixels[2] > 10 {
		t.Fatalf("overlay samples %v", pixels)
	}
	t.Logf("PGS denied as text, forced libx264, grayscale at 0.5/2/4 s = %v", pixels)
}
