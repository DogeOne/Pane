package files

import (
	"fmt"
	"os"
	"path/filepath"
	"testing"
)

func TestSidecarDiscoveryAndScope(t *testing.T) {
	r, root := fixture(t)
	dir := filepath.Join(root, "sub")
	must(t, os.Mkdir(dir, 0700))
	must(t, r.Add("inner", dir, full))
	write := func(name string) {
		t.Helper()
		must(t, os.WriteFile(filepath.Join(dir, name), []byte(name), 0600))
	}
	for _, name := range []string{"Movie.mkv", "Movie.srt", "movie.zh.ASS", "MOVIE.en.vtt", "Movie-jpn.sSa", "Movie_zh-cn.forced.srt",
		"Movie.cht.srt", "Movie_chs.srt", "Movie.forced.VTT", "Movie.secret.srt", "Movie.big.srt", "Movie1.srt", "Movie..srt", "Other.srt", "Movie.en.txt", "Movie.txt.bak"} {
		write(name)
	}
	must(t, os.WriteFile(filepath.Join(root, "Movie.fr.srt"), nil, 0600))
	must(t, os.Mkdir(filepath.Join(dir, "Movie.dir.srt"), 0700))
	must(t, os.Truncate(filepath.Join(dir, "Movie.big.srt"), MaxSidecarBytes+1))
	must(t, os.Link(filepath.Join(dir, "Other.srt"), filepath.Join(dir, "Movie.hard.srt")))
	if err := os.Symlink(filepath.Join(dir, "Movie.srt"), filepath.Join(dir, "Movie.soft.srt")); err != nil {
		t.Log("symbolic link unavailable", err)
	}
	var tags TrashPaths
	tags.Add("inner", "MOVIE.secret.srt", false)
	video, err := r.Stat(device, Path("main", "sub/Movie.mkv"))
	must(t, err)
	find := func(d string, v FileVersion) ([]Sidecar, error) {
		return r.Sidecars(t.Context(), d, video.FileID, v, &tags)
	}
	_, err = find("other", video.Version)
	want(t, err, FileIDExpired)
	stale := video.Version
	stale.Size++
	_, err = find(device, stale)
	want(t, err, VersionMismatch)
	got, err := find(device, video.Version)
	must(t, err)
	expected := map[string]string{"Movie.srt": "", "movie.zh.ASS": "zh", "MOVIE.en.vtt": "en", "Movie-jpn.sSa": "ja",
		"Movie_zh-cn.forced.srt": "zh-CN", "Movie.cht.srt": "zh-Hant", "Movie_chs.srt": "zh-Hans", "Movie.forced.VTT": ""}
	for _, item := range got {
		lang, ok := expected[item.Name]
		if !ok || item.Language != lang || item.Format != subtitleFormat(item.Name) || item.FileID == "" {
			t.Fatal(item)
		}
		delete(expected, item.Name)
		_, err = r.OpenVerifiedReader(t.Context(), device, SnapshotID(item.FileID), Download, &item.Version)
		want(t, err, AccessDenied)
		_, err = r.Stat(device, ID(item.FileID))
		want(t, err, AccessDenied)
		reader, err := r.OpenVerifiedReader(t.Context(), device, SnapshotID(item.FileID), Preview, &item.Version)
		must(t, err)
		format, err := reader.SidecarFormat(&tags)
		must(t, err)
		if format != item.Format {
			t.Fatal(format)
		}
		must(t, reader.Close())
	}
	if len(expected) != 0 {
		t.Fatal("missing sidecars", expected)
	}
	tags.Add("main", "sub", true)
	_, err = find(device, video.Version)
	want(t, err, AccessDenied)
}

func TestSidecarLimitsAndPermissions(t *testing.T) {
	r, root := fixture(t)
	for i := range 24 {
		must(t, os.WriteFile(filepath.Join(root, fmt.Sprintf("Show.%02d.srt", i)), nil, 0600))
	}
	must(t, os.WriteFile(filepath.Join(root, "Show.mp4"), nil, 0600))
	for _, p := range []Permissions{full, {Stat: true, Preview: true}, {Stat: true, Browse: true}} {
		must(t, r.UpdatePermissions("main", p, nil))
		video, err := r.Stat(device, Path("main", "Show.mp4"))
		must(t, err)
		got, err := r.Sidecars(t.Context(), device, video.FileID, video.Version, nil)
		if !p.Preview {
			want(t, err, AccessDenied)
		} else if err != nil || got == nil || p.Browse && len(got) != 16 || !p.Browse && len(got) != 0 {
			t.Fatal(p, len(got), err)
		}
		r.RevokeDevice(device)
		_, err = r.Sidecars(t.Context(), device, video.FileID, video.Version, nil)
		want(t, err, FileIDExpired)
	}
}
