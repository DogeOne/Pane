package updater

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/json/v2"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"pane/daemon/internal/winres"
)

func TestVersion(t *testing.T) {
	for _, tc := range []struct {
		tag, current string
		want         bool
	}{
		{"v1.10.0", "1.9.9", true}, {"v1.2.3", "v1.2.3", false}, {"1.2.9", "2.0.1", false}, {"v1.0.0", "dev", true},
	} {
		if ok, err := newer(tc.tag, tc.current); err != nil || ok != tc.want {
			t.Fatal(tc, ok, err)
		}
	}
	for _, bad := range []string{"dev", "1.2", "V1.2.3", "1.2.3-rc.2", "1.0.0.1", "1.03.4", "65536.0.0", "1.2.-1", "1.2.3/.."} {
		if _, ok := parseVersion(bad); ok {
			t.Fatal(bad)
		}
	}
}

func TestOrigins(t *testing.T) {
	c := config{}
	for _, tc := range []struct {
		raw          string
		api, allowed bool
	}{
		{"https://api.github.com" + latest, true, true},
		{"https://api.github.com" + latest + "?x", true, false},
		{"https://api.github.com" + latest, false, false},
		{"https://github.com/asset", false, true},
		{"https://github.com/asset", true, false},
		{"https://objects.githubusercontent.com/blob?sig=x", false, true},
		{"https://release-assets.githubusercontent.com/a", false, true},
		{"http://github.com/asset", false, false},
		{"https://github.com:444/a", false, false},
		{"https://github.com@host.test/a", false, false},
		{"https://x@github.com/a", false, false},
		{"https://github.com.evil.test/a", false, false},
		{"http://127.0.0.1:8080/a", false, false},
	} {
		u, err := url.Parse(tc.raw)
		if err != nil || c.allowed(u, tc.api) != tc.allowed {
			t.Fatal(tc)
		}
	}
	a := asset{Name: "x.exe", URL: "https://github.com/DogeOne/Pane/releases/download/v1.0.0/x.exe"}
	if !c.validAsset(a, "v1.0.0") || c.validAsset(a, "v1.0.1") {
		t.Fatal("asset tag not pinned")
	}
	other := httptest.NewServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) { t.Error("followed off-origin redirect") }))
	defer other.Close()
	local := httptest.NewServer(http.RedirectHandler(other.URL, 302))
	defer local.Close()
	c = config{base: local.URL, client: local.Client()}
	for _, api := range []bool{true, false} {
		if _, err := c.fetch(t.Context(), c.apiURL(), api, 32); err == nil {
			t.Fatal("redirect accepted")
		}
	}
}

func TestWindowsProxy(t *testing.T) {
	u, _ := url.Parse("https://api.github.com" + latest)
	for _, tc := range []struct{ server, bypass, want string }{
		{"127.0.0.1:7897", "", "http://127.0.0.1:7897"},
		{"http=a:80;HTTPS=proxy:7897;ftp=no", "<local>;*.example.org", "http://proxy:7897"},
		{"http=a:80", "", ""},
		{"https=proxy:3128", "*.GitHub.com;local", ""},
		{"proxy:3128", "api.github.com:443", ""},
		{"https=https://proxy:9999", "https://*.github.com", ""},
	} {
		p, err := windowsProxy(u, tc.server, tc.bypass)
		var got string
		if p != nil {
			got = p.String()
		}
		if err != nil || got != tc.want {
			t.Fatal(tc, got, err)
		}
	}
}

func TestChecksum(t *testing.T) {
	sum := strings.Repeat("ab", 32)
	good := sum + "  file.exe"
	if got, err := checksum([]byte("# build\r\n"+good+"\r\n"), "file.exe"); err != nil || got != sum {
		t.Fatal(got, err)
	}
	for _, bad := range []string{good + "x", strings.ToUpper(sum) + "  file.exe", good[1:], good + "\n" + good, "z" + good[1:], sum + " file.exe", ""} {
		if _, err := checksum([]byte(bad), "file.exe"); err == nil {
			t.Fatal("accepted", bad)
		}
	}
	if err := stream(io.Discard, strings.NewReader("too long"), sum, 3, func(int64, int64) {}); err != errIntegrity {
		t.Fatal(err)
	}
}

const slim = "Pane-Setup-v1.2.0-windows-amd64.exe"
const full = "Pane-Setup-v1.2.0-windows-amd64-full.exe"

func TestReleaseFlow(t *testing.T) {
	for _, mode := range []string{"installed", "portable", "path", "noFull", "missingSum", "badHash", "badPE", "oversize", "oversizeManifest", "staleRegistration", "draft", "preview", "older", "busy"} {
		t.Run(mode, func(t *testing.T) {
			dir, root := filepath.Join(t.TempDir(), "Pane test"), t.TempDir()
			tools := filepath.Join(dir, "ffmpeg", "bin")
			if mode == "path" {
				tools = t.TempDir()
			}
			if mode == "installed" || mode == "path" {
				if err := os.MkdirAll(tools, 0700); err != nil {
					t.Fatal(err)
				}
				for _, name := range []string{"ffmpeg.exe", "ffprobe.exe"} {
					if err := os.WriteFile(filepath.Join(tools, name), []byte("fixture"), 0600); err != nil {
						t.Fatal(err)
					}
				}
			}
			chosen := full
			if mode == "installed" || mode == "noFull" || mode == "path" {
				chosen = slim
			}
			payload := bytes.Repeat([]byte("setup"), 32000)
			sum := fmt.Sprintf("%x", sha256.Sum256(payload))
			if mode == "badHash" {
				sum = strings.Repeat("0", 64)
			}
			unblock := make(chan struct{})
			handler := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				origin := "http://" + r.Host
				switch r.URL.Path {
				case latest:
					rel := release{Tag: "v1.2.0", Body: "Release notes 🎉", Draft: mode == "draft", Prerelease: mode == "preview"}
					if mode == "older" {
						rel.Tag = "v1.0.0"
					}
					for _, name := range []string{slim, full, "SHA256SUMS.txt"} {
						if name == full && mode == "noFull" {
							continue
						}
						a := asset{Name: name, URL: origin + "/" + name}
						if name != "SHA256SUMS.txt" {
							a.Size = int64(len(payload))
						}
						rel.Assets = append(rel.Assets, a)
					}
					b, _ := json.Marshal(rel)
					w.Write(b)
				case "/SHA256SUMS.txt":
					if mode == "oversizeManifest" {
						w.(http.Flusher).Flush()
						w.Write(bytes.Repeat([]byte("#"), maxManifest+1))
						return
					}
					if mode != "missingSum" {
						fmt.Fprintf(w, "%s  %s\r\n", sum, chosen)
					}
				case "/" + chosen:
					if mode == "missingSum" || mode == "oversizeManifest" {
						t.Error("download without checksum")
					}
					http.Redirect(w, r, "/blob", 302)
				case "/blob":
					if mode == "oversize" {
						w.Header().Set("Content-Length", fmt.Sprint(maxSetup+1))
						return
					}
					if mode == "busy" {
						w.Write(payload[:1000])
						w.(http.Flusher).Flush()
						select {
						case <-unblock:
						case <-r.Context().Done():
							return
						}
						w.Write(payload[1000:])
					} else {
						w.Write(payload)
					}
				default:
					t.Errorf("unexpected request: %s", r.URL.Path)
					w.WriteHeader(404)
				}
			})
			srv := httptest.NewServer(handler)
			defer srv.Close()
			registered := dir
			if mode == "portable" {
				registered = t.TempDir()
			}
			var launched bool
			cfg := config{
				base: srv.URL, client: srv.Client(),
				executable: func() string { return filepath.Join(dir, "Pane.exe") },
				registered: func() string { return registered },
				path:       func() string { return tools },
				tempRoot:   func() string { return root },
				verify: func(name, ver string) error {
					data, err := os.ReadFile(name)
					if err != nil || ver != "1.2.0" || !bytes.Equal(data, payload) || filepath.Base(name) != chosen {
						t.Error("wrong payload", name, err)
					}
					if mode == "badPE" {
						return errIntegrity
					}
					return nil
				},
				launch: func(name string, args ...string) error {
					launched = true
					if mode == "portable" && len(args) != 0 || mode != "portable" && !slices.Equal(args, []string{"--install", "--silent", "--dir", dir}) {
						t.Error(args)
					}
					return nil
				}}
			m := newManager("1.1.0", cfg)
			defer m.Close()
			if _, err := m.Install(); err == nil {
				t.Fatal("installed without release")
			}
			if _, err := m.Check(); err != nil {
				t.Fatal(err)
			}
			m.workers.Wait()
			s := m.Status()
			if mode == "draft" || mode == "preview" || mode == "older" {
				if s.State != "current" {
					t.Fatal(s)
				}
				return
			}
			if s.State != "available" || s.Installed != (mode != "portable") || s.Notes != "Release notes 🎉" || (s.Variant == "Slim") != (chosen == slim) {
				t.Fatal(s)
			}
			if mode == "staleRegistration" {
				registered = ""
			}
			if _, err := m.Install(); err != nil {
				t.Fatal(err)
			}
			if mode == "busy" {
				deadline := time.Now().Add(3 * time.Second)
				for m.Status().DownloadedBytes == 0 && time.Now().Before(deadline) {
					time.Sleep(time.Millisecond)
				}
				if v := m.Status(); v.DownloadedBytes != 1000 || v.TotalBytes != int64(len(payload)) {
					t.Fatal(v)
				}
				if _, err := m.Check(); err == nil {
					t.Fatal("overlapping check")
				}
				if _, err := m.Install(); err == nil {
					t.Fatal("overlapping install")
				}
				close(unblock)
			}
			m.workers.Wait()
			s = m.Status()
			switch mode {
			case "installed", "portable", "path", "noFull", "busy":
				if !launched || s.State != "launched" || s.DownloadedBytes != int64(len(payload)) {
					t.Fatal(s)
				}
			default:
				entries, err := os.ReadDir(root)
				if launched || s.State != "failed" || s.Error == "" || err != nil || len(entries) != 0 {
					t.Fatal(s, entries, err)
				}
			}
		})
	}
}

func TestRealVersionResource(t *testing.T) {
	// Build a local fixture with Pane's actual version resource. Never run it.
	ico, err := winres.PaneIcon()
	if err != nil {
		t.Fatal(err)
	}
	obj, err := winres.Generate(ico, winres.Metadata{Version: "1.2.0", Description: "Pane Setup", InternalName: "pane-setup", OriginalFilename: "Pane-Setup.exe"})
	if err != nil {
		t.Fatal(err)
	}
	dir := t.TempDir()
	for name, b := range map[string][]byte{"go.mod": []byte("module fixture\n\ngo 1.27.0\n"), "main.go": []byte("package main\nfunc main(){}\n"), "resource_windows_amd64.syso": obj} {
		if err := os.WriteFile(filepath.Join(dir, name), b, 0600); err != nil {
			t.Fatal(err)
		}
	}
	exe := filepath.Join(dir, "fixture.exe")
	ctx, cancel := context.WithTimeout(t.Context(), time.Minute)
	defer cancel()
	cmd := exec.CommandContext(ctx, "go", "build", "-mod=readonly", "-o", exe, ".")
	cmd.Dir = dir
	cmd.Env = append(os.Environ(), "GOWORK=off", "GOPROXY=off", "GOTOOLCHAIN=local", "CGO_ENABLED=0")
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatal(err, string(out))
	}
	info, err := os.Stat(exe)
	if err != nil {
		t.Fatal(err)
	}
	locked, err := lockInstaller(exe, info)
	if err != nil {
		t.Fatal(err)
	}
	defer locked.Close()
	if err := verifyPE(exe, "1.2.0"); err != nil {
		t.Fatal(err)
	}
	if verifyPE(exe, "1.3.0") == nil || verifyPE(filepath.Join(dir, "main.go"), "1.2.0") == nil {
		t.Fatal("accepted invalid resource")
	}
}

func TestToolDetection(t *testing.T) {
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, "ffmpeg.exe"), []byte("fixture"), 0600); err != nil {
		t.Fatal(err)
	}
	if hasTools(dir, "") {
		t.Fatal("missing ffprobe")
	}
	if err := os.WriteFile(filepath.Join(dir, "ffprobe.exe"), []byte("fixture"), 0600); err != nil {
		t.Fatal(err)
	}
	if !hasTools(dir, "") {
		t.Fatal("missed adjacent tools")
	}
	bin := t.TempDir()
	if err := os.WriteFile(filepath.Join(bin, "ffprobe.exe"), []byte("fixture"), 0600); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(filepath.Join(bin, "missing.exe"), filepath.Join(bin, "ffmpeg.exe")); err != nil {
		t.Skip(err)
	}
	if hasTools(t.TempDir(), bin) {
		t.Fatal("dangling link counted as FFmpeg")
	}
}

func TestWebRedirectFallbackOnAPIRateLimit(t *testing.T) {
	for _, tc := range []struct {
		name           string
		apiCode        int
		current, tag   string
		badLocation    string
		wantState      string
		wantLaunched   bool
	}{
		{"403-current", http.StatusForbidden, "1.3.0", "v1.3.0", "", "current", false},
		{"429-upgrade", http.StatusTooManyRequests, "1.3.0", "v1.3.1", "", "available", true},
		{"403-prerelease", http.StatusForbidden, "1.3.0", "v1.4.0-rc.1", "", "current", false},
		{"403-cross-origin", http.StatusForbidden, "1.3.0", "v1.3.1", "https://evil.test/DogeOne/Pane/releases/tag/v1.3.1", "failed", false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			dir, root := filepath.Join(t.TempDir(), "Pane"), t.TempDir()
			payload := bytes.Repeat([]byte("setup131"), 8000)
			sum := fmt.Sprintf("%x", sha256.Sum256(payload))
			fullName := "Pane-Setup-v1.3.1-windows-amd64-full.exe"
			slimName := "Pane-Setup-v1.3.1-windows-amd64.exe"
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				switch r.URL.Path {
				case latest:
					w.WriteHeader(tc.apiCode)
				case webLatest:
					loc := webTagPrefix + tc.tag
					if tc.badLocation != "" {
						loc = tc.badLocation
					}
					w.Header().Set("Location", loc)
					w.WriteHeader(http.StatusFound)
				case webDownloadPrefix + tc.tag + "/SHA256SUMS.txt":
					fmt.Fprintf(w, "# Pane 1.3.1\r\n# %s %d bytes\r\n%s  %s\r\n# %s %d bytes\r\n%s  %s\r\n",
						fullName, len(payload), sum, fullName, slimName, len(payload), sum, slimName)
				case webDownloadPrefix + tc.tag + "/" + fullName:
					w.Write(payload)
				default:
					t.Errorf("unexpected path %s", r.URL.Path)
					w.WriteHeader(http.StatusNotFound)
				}
			}))
			defer srv.Close()
			var launched bool
			cfg := config{
				base: srv.URL, client: srv.Client(),
				executable: func() string { return filepath.Join(dir, "Pane.exe") },
				registered: func() string { return dir },
				path:       func() string { return "" },
				tempRoot:   func() string { return root },
				verify: func(name, ver string) error {
					if ver != "1.3.1" || filepath.Base(name) != fullName {
						t.Errorf("unexpected verify %s %s", name, ver)
					}
					return nil
				},
				launch: func(string, ...string) error { launched = true; return nil },
			}
			m := newManager(tc.current, cfg)
			defer m.Close()
			if _, err := m.Check(); err != nil {
				t.Fatal(err)
			}
			m.workers.Wait()
			s := m.Status()
			if s.State != tc.wantState {
				t.Fatalf("state=%s want=%s status=%+v", s.State, tc.wantState, s)
			}
			if tc.wantLaunched {
				if s.AvailableVersion != "1.3.1" || s.TotalBytes != int64(len(payload)) || s.Variant != "Full" {
					t.Fatalf("unexpected available status: %+v", s)
				}
				if _, err := m.Install(); err != nil {
					t.Fatal(err)
				}
				m.workers.Wait()
				if !launched || m.Status().State != "launched" {
					t.Fatalf("install failed: launched=%v status=%+v", launched, m.Status())
				}
			}
		})
	}
}
