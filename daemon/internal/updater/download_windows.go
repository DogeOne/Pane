package updater

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"io"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"strconv"
	"strings"
)

const (
	latest            = "/repos/DogeOne/Pane/releases/latest"
	webLatest         = "/DogeOne/Pane/releases/latest"
	webTagPrefix      = "/DogeOne/Pane/releases/tag/"
	webDownloadPrefix = "/DogeOne/Pane/releases/download/"
	maxManifest       = 256 << 10
	maxSetup          = 512 << 20
)

var (
	errIntegrity = errors.New("invalid update metadata or file")
	errDownload  = errors.New("update download failed")
	errLaunch    = errors.New("setup could not be started")
)

type httpStatusError struct{ code int }

func (e httpStatusError) Error() string { return "http status " + strconv.Itoa(e.code) }
func (httpStatusError) Unwrap() error   { return errDownload }

func (c config) apiURL() string {
	if c.base != "" {
		return c.base + latest
	}
	return "https://api.github.com" + latest
}

func (c config) webLatestURL() string {
	if c.base != "" {
		return c.base + webLatest
	}
	return "https://github.com" + webLatest
}

func (c config) webDownloadURL(tag, name string) string {
	if c.base != "" {
		return c.base + webDownloadPrefix + tag + "/" + name
	}
	return "https://github.com" + webDownloadPrefix + tag + "/" + name
}

func (c config) allowed(u *url.URL, api bool) bool {
	if u.User != nil || u.Fragment != "" || u.Opaque != "" || u.Host == "" {
		return false
	}
	if c.base != "" {
		if u.Scheme != "http" || u.Hostname() != "127.0.0.1" || u.Port() == "" || "http://"+u.Host != c.base {
			return false
		}
	} else if u.Scheme != "https" {
		return false
	}
	if api {
		return u.String() == c.apiURL()
	}
	if c.base != "" {
		return true
	}
	switch u.Host {
	case "github.com", "objects.githubusercontent.com", "release-assets.githubusercontent.com":
		return true
	}
	return false
}

// GitHub metadata must describe the exact release asset. Only subsequent
// redirects may go to the signed object storage origins.
func (c config) validAsset(a asset, tag string) bool {
	u, err := url.Parse(a.URL)
	if a.Name == "" || err != nil || !c.allowed(u, false) {
		return false
	}
	if c.base != "" {
		return true
	}
	return a.URL == "https://github.com/DogeOne/Pane/releases/download/"+tag+"/"+a.Name
}

func (c config) get(ctx context.Context, raw string, api bool, limit int64) (*http.Response, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, raw, nil)
	if err != nil || !c.allowed(req.URL, api) {
		return nil, errIntegrity
	}
	req.Header.Set("User-Agent", "Pane-Updater")
	req.Header.Set("Accept-Encoding", "identity")
	client := *c.client
	client.CheckRedirect = func(next *http.Request, via []*http.Request) error {
		if api || len(via) >= 6 || !c.allowed(next.URL, false) {
			return errIntegrity
		}
		return nil
	}
	res, err := client.Do(req)
	if err != nil {
		return nil, errDownload
	}
	if res.StatusCode != http.StatusOK || res.ContentLength > limit {
		code := res.StatusCode
		res.Body.Close()
		if code != http.StatusOK {
			return nil, httpStatusError{code}
		}
		return nil, errDownload
	}
	return res, nil
}

// GitHub's unauthenticated REST API shares a 60 req/hr quota across proxy exit
// IPs, while the public web redirect has no API quota. Capture only the single
// tag redirect on github.com without downloading HTML.
func (c config) latestTagViaWeb(ctx context.Context) (string, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, c.webLatestURL(), nil)
	if err != nil || !c.allowed(req.URL, false) {
		return "", errIntegrity
	}
	req.Header.Set("User-Agent", "Pane-Updater")
	req.Header.Set("Accept-Encoding", "identity")
	client := *c.client
	client.CheckRedirect = func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }
	res, err := client.Do(req)
	if err != nil {
		return "", errDownload
	}
	defer res.Body.Close()
	if res.StatusCode < 300 || res.StatusCode >= 400 {
		return "", httpStatusError{res.StatusCode}
	}
	loc, err := req.URL.Parse(res.Header.Get("Location"))
	if err != nil || !c.allowed(loc, false) || loc.Host != req.URL.Host || loc.RawQuery != "" || loc.Fragment != "" {
		return "", errIntegrity
	}
	if !strings.HasPrefix(loc.Path, webTagPrefix) {
		return "", errIntegrity
	}
	tag := strings.TrimPrefix(loc.Path, webTagPrefix)
	if tag == "" || strings.ContainsAny(tag, "/\\ \t\r\n") {
		return "", errIntegrity
	}
	return tag, nil
}

// manifestSizes reads both the verified checksum entries and optional
// "# <name> <bytes> bytes" comments emitted by scripts/build-release.ps1.
func manifestAssets(data []byte) (map[string]int64, error) {
	sizes := make(map[string]int64)
	pending := make(map[string]int64)
	for _, line := range strings.Split(string(data), "\n") {
		line = strings.TrimSuffix(line, "\r")
		if line == "" {
			continue
		}
		if strings.HasPrefix(line, "# ") {
			parts := strings.Fields(strings.TrimPrefix(line, "# "))
			if len(parts) == 3 && parts[2] == "bytes" {
				if n, err := strconv.ParseInt(parts[1], 10, 64); err == nil && n > 0 && n <= maxSetup {
					pending[parts[0]] = n
				}
			}
			continue
		}
		if strings.HasPrefix(line, "#") {
			continue
		}
		sum, file, ok := strings.Cut(line, "  ")
		if !ok || file == "" || len(sum) != 64 || strings.ToLower(sum) != sum {
			return nil, errIntegrity
		}
		if _, err := hex.DecodeString(sum); err != nil {
			return nil, errIntegrity
		}
		if _, dup := sizes[file]; dup {
			return nil, errIntegrity
		}
		sizes[file] = pending[file]
	}
	if len(sizes) == 0 {
		return nil, errIntegrity
	}
	return sizes, nil
}

func (c config) fetch(ctx context.Context, raw string, api bool, limit int64) ([]byte, error) {
	res, err := c.get(ctx, raw, api, limit)
	if err != nil {
		return nil, err
	}
	defer res.Body.Close()
	b, err := io.ReadAll(io.LimitReader(res.Body, limit+1))
	if err != nil || int64(len(b)) > limit {
		return nil, errDownload
	}
	return b, nil
}

func checksum(data []byte, name string) (string, error) {
	var found string
	for _, line := range strings.Split(string(data), "\n") {
		line = strings.TrimSuffix(line, "\r")
		if line == "" || strings.HasPrefix(line, "#") {
			continue
		}
		sum, file, ok := strings.Cut(line, "  ")
		if !ok || file == "" || len(sum) != 64 || strings.ToLower(sum) != sum {
			return "", errIntegrity
		}
		if _, err := hex.DecodeString(sum); err != nil {
			return "", errIntegrity
		}
		if file == name {
			if found != "" {
				return "", errIntegrity
			}
			found = sum
		}
	}
	if found == "" {
		return "", errIntegrity
	}
	return found, nil
}

func (c config) install(ctx context.Context, p plan, progress func(int64, int64)) error {
	data, err := c.fetch(ctx, p.manifest.URL, false, maxManifest)
	if err != nil {
		return err
	}
	expected, err := checksum(data, p.setup.Name)
	if err != nil {
		return err
	}
	res, err := c.get(ctx, p.setup.URL, false, maxSetup)
	if err != nil {
		return err
	}
	defer res.Body.Close()
	total := p.setup.Size
	if total == 0 {
		total = max(res.ContentLength, 0)
	}
	if res.ContentLength >= 0 && total != res.ContentLength {
		return errIntegrity
	}
	dir, err := privateDir(c.tempRoot())
	if err != nil {
		return err
	}
	launched := false
	defer func() {
		if !launched {
			_ = os.RemoveAll(dir)
		}
	}()
	name := filepath.Join(dir, p.setup.Name)
	file, err := os.OpenFile(name, os.O_EXCL|os.O_WRONLY|os.O_CREATE, 0600)
	if err != nil {
		return err
	}
	info, err := file.Stat()
	if err == nil {
		err = stream(file, res.Body, expected, total, progress)
	}
	if closeErr := file.Close(); err == nil {
		err = closeErr
	}
	if err != nil {
		return err
	}
	// Pin the same file read-only until CreateProcess has opened its image.
	lock, err := lockInstaller(name, info)
	if err != nil {
		return errIntegrity
	}
	defer lock.Close()
	// Closing the writer is necessary before requesting a deny-write handle.
	// Check the bytes again under that lock, covering in-place changes during
	// the handoff as well as a mismatched file identity.
	h := sha256.New()
	if n, err := io.Copy(h, io.LimitReader(lock, maxSetup+1)); err != nil || n > maxSetup || hex.EncodeToString(h.Sum(nil)) != expected {
		return errIntegrity
	}
	if c.verify(name, p.version) != nil {
		return errIntegrity
	}
	var args []string
	if p.installDir != "" {
		if !strings.EqualFold(filepath.Clean(c.registered()), p.installDir) {
			return errLaunch
		}
		args = []string{"--install", "--silent", "--dir", p.installDir}
	}
	if ctx.Err() != nil || c.launch(name, args...) != nil {
		return errLaunch
	}
	launched = true
	return nil
}

func stream(dst io.Writer, src io.Reader, expected string, total int64, progress func(int64, int64)) error {
	h := sha256.New()
	out := io.MultiWriter(dst, h)
	buf := make([]byte, 64<<10)
	var done int64
	limit := int64(maxSetup)
	if total > 0 {
		limit = min(limit, total)
	}
	src = io.LimitReader(src, limit+1)
	for {
		n, err := src.Read(buf)
		if done+int64(n) > limit {
			return errIntegrity
		}
		if n > 0 {
			if _, e := out.Write(buf[:n]); e != nil {
				return e
			}
			done += int64(n)
			progress(done, total)
		}
		if err == io.EOF {
			break
		}
		if err != nil {
			return err
		}
	}
	if done == 0 || total > 0 && total != done || hex.EncodeToString(h.Sum(nil)) != expected {
		return errIntegrity
	}
	return nil
}
