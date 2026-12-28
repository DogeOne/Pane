package store

import (
	"path/filepath"
	"strings"
	"testing"
)

func TestWANSettings(t *testing.T) {
	path := filepath.Join(t.TempDir(), "host.db")
	db, err := OpenHost(path)
	if err != nil {
		t.Fatal(err)
	}
	if got, err := db.WANSettings(); err != nil || got != (WANSettings{}) {
		t.Fatal("not disabled by default", got, err)
	}
	for _, endpoint := range []string{"", "203.0.113.2:1", "[240e::5]:65535", "Home.ddns-net.example:44771", strings.Repeat("abc.", 62) + "ab.cd:80"} {
		want := WANSettings{true, true, endpoint}
		if got, err := db.SetWANSettings(want); err != nil || got != want {
			t.Fatal("valid endpoint", got, err)
		}
	}
	before, err := db.WANSettings()
	if err != nil {
		t.Fatal(err)
	}
	for _, endpoint := range []string{
		"localhost:1", "home:1", ":80", "home.test", "home.test:", "home.test:0", "home.test:01", "home.test:+10",
		"home.test:-1", "home.test:65536", "home.test: 1", " home.test:80", "home.test:80\n", "home..test:1",
		"home.test.:1", "-home.test:1", "home-.test:1", "user@home.test:1", "host_name.test:1", "https://x.y:1",
		"x.y/test:1", "x.y:1/path", "host.test\\path:1", "[x.y]:80", "192.0.2.300:1", "001.2.3.4:1",
		"0.0.0.0:80", "127.0.0.2:80", "224.0.0.1:80", "[::]:1", "[::1]:1", "[::ffff:127.0.0.1]:1",
		"[ff02::1]:80", "240e::1:80", "[240e::1%7]:80", "[1.2.3.4]:80",
		strings.Repeat("a", 64) + ".test:80", strings.Repeat("abc.", 62) + "abc.cd:80",
	} {
		if _, err := db.SetWANSettings(WANSettings{CustomEndpoint: endpoint}); err == nil {
			t.Errorf("accepted %q", endpoint)
		}
	}
	if err = db.Close(); err != nil {
		t.Fatal(err)
	}
	db, err = OpenHost(path)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	if got, err := db.WANSettings(); err != nil || got != before || !got.Enabled || !got.AllowOverlay {
		t.Fatal("update lost after restart or invalid edit", got, err)
	}
}
