package media

import (
	"path/filepath"
	"testing"
)

func TestPreviewFormats(t *testing.T) {
	for _, tc := range []struct {
		ext, codec string
		image      bool
	}{
		{"jpg", "mjpeg", true}, {"jpeg", "mjpeg", true}, {"gif", "gif", true}, {"bmp", "bmp", true},
		{"webp", "libwebp", true}, {"avif", "libaom-av1", true},
		{"m4v", "libx264", false}, {"mkv", "libx264", false}, {"mov", "libx264", false},
		{"webm", "libvpx", false}, {"avi", "mpeg4", false}, {"ts", "libx264", false}, {"m2ts", "libx264", false},
		{"flv", "flv", false}, {"wmv", "wmv2", false}, {"mpg", "mpeg2video", false}, {"mpeg", "mpeg2video", false},
	} {
		t.Run(tc.ext, func(t *testing.T) {
			b := newBench(t, func(t *testing.T, root string) string {
				duration := "3"
				if tc.ext == "m2ts" {
					duration = "18"
				}
				args := []string{"-nostdin", "-f", "lavfi", "-i", "testsrc2=size=320x180:rate=25:duration=" + duration, "-c:v", tc.codec, "-threads", "1"}
				if tc.image {
					args = append(args, "-frames:v", "1")
				}
				filename := "sample." + tc.ext
				tool(t, "ffmpeg", append(args, filepath.Join(root, filename))...)
				return filename
			}, Config{})
			p, err := b.Thumbnail(t.Context(), ThumbnailRequest{b.src, 160})
			must(t, err)
			if (p.DurationMs == 0) != tc.image {
				t.Fatalf("duration %d", p.DurationMs)
			}
			checkJPEG(t, p, 160, 90)
			if !tc.image {
				strip, err := b.Filmstrip(t.Context(), FilmstripRequest{Source: b.src, FrameCount: 4, FrameWidth: 80})
				must(t, err)
				checkJPEG(t, strip, 320, 46)
			}
		})
	}
}
