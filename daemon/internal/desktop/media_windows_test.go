package desktop

import (
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"testing"
	"time"
)

func awaitReadiness(t *testing.T, c *Controller) MediaReadiness {
	t.Helper()
	until := time.Now().Add(20 * time.Second)
	for time.Now().Before(until) {
		if !c.mediaStatus().Checking {
			s, err := c.Status()
			check(t, err)
			return s.Media
		}
		time.Sleep(10 * time.Millisecond)
	}
	t.Fatal("media check did not finish")
	return MediaReadiness{}
}

func TestMediaReadinessRecheck(t *testing.T) {
	cfg := loopback(t.TempDir())
	cfg.FFmpegDir = t.TempDir()
	c, err := Start(cfg)
	check(t, err)
	defer c.Close()
	if m := awaitReadiness(t, c); m.FFmpeg != "missing" || m.FFprobe != "missing" || m.ExplicitDir != cfg.FFmpegDir {
		t.Fatal(m)
	}
	check(t, os.WriteFile(filepath.Join(cfg.FFmpegDir, "ffprobe.exe"), []byte("broken"), 0600))
	result, err := c.handle(request{Method: "media.recheck"})
	check(t, err)
	m := result.(MediaReadiness)
	if !m.Checking || m.FFmpeg != "checking" || m.FFprobe != "checking" || len(m.Encoders) != 0 {
		t.Fatal(m)
	}
	if m = awaitReadiness(t, c); m.FFmpeg != "missing" || m.FFprobe != "failed" {
		t.Fatal(m)
	}
	check(t, os.Rename(filepath.Join(cfg.FFmpegDir, "ffprobe.exe"), filepath.Join(cfg.FFmpegDir, "ffmpeg.exe")))
	c.checkMedia(true)
	if m = awaitReadiness(t, c); m.FFmpeg != "failed" || m.FFprobe != "missing" {
		t.Fatal(m)
	}
	check(t, c.Close())
	assertNoMediaChildren(t)
}

func TestMediaReadinessSynthetic(t *testing.T) {
	for _, tool := range []string{"ffmpeg.exe", "ffprobe.exe"} {
		if _, err := exec.LookPath(tool); err != nil {
			t.Skip("media tools unavailable")
		}
	}
	c := launch(t, t.TempDir())
	m := awaitReadiness(t, c)
	if m.FFmpeg != "ready" || m.FFprobe != "ready" || !slices.Contains(m.Encoders, "libx264") {
		t.Fatal(m)
	}
	t.Log("Verified encoders", m.Encoders)
}

func TestRecheckDiscoversNewBundle(t *testing.T) {
	root := t.TempDir()
	t.Setenv("PATH", t.TempDir())
	c := launch(t, t.TempDir())
	if m := awaitReadiness(t, c); m.FFmpeg != "missing" || m.FFprobe != "missing" {
		t.Fatal(m)
	}
	// Stand in for a newly installed bundle without writing near the test binary.
	c.autostart.exe = filepath.Join(root, "host.exe")
	dir := filepath.Join(root, "ffmpeg", "bin")
	check(t, os.MkdirAll(dir, 0700))
	check(t, os.WriteFile(filepath.Join(dir, "ffprobe.exe"), []byte("broken"), 0600))
	c.checkMedia(true)
	if m := awaitReadiness(t, c); m.FFmpeg != "missing" || m.FFprobe != "failed" {
		t.Fatal(m)
	}
}
