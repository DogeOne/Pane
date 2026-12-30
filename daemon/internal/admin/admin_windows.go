// Package admin provides authenticated local bootstrap and administration.
// No LAN listener mounts this handler or returns its bearer credentials.
package admin

import (
	"bytes"
	"context"
	"crypto/subtle"
	"crypto/tls"
	"encoding/json/v2"
	"errors"
	"io"
	"log"
	"net"
	"net/http"
	"net/netip"
	"os"
	"path/filepath"
	"sync"
	"time"

	"pane/daemon/internal/crypto"
	"pane/daemon/internal/files"
	"pane/daemon/internal/netguard"
	"pane/daemon/internal/store"
	"pane/daemon/internal/updater"
)

type endpoint struct {
	Address string `json:"address"`
	Pin     string `json:"pin"`
	Token   string `json:"token"`
}

type Share struct {
	ID          string            `json:"shareId"`
	Path        string            `json:"path"`
	Permissions files.Permissions `json:"permissions"`
}

type ShareUpdateRequest struct {
	ID          string            `json:"shareId"`
	Permissions files.Permissions `json:"permissions"`
}

type ShareUpdate = ShareUpdateRequest

type RemoteControlStatus struct {
	Settings      store.RemoteControlSettings `json:"settings"`
	ActiveSession bool                        `json:"activeSession"`
}

// A stale permission checkbox must never re-enable a disabled host.
type RemoteControlUpdate struct {
	Enabled        *bool `json:"enabled,omitzero"`
	AllowInput     *bool `json:"allowInput,omitzero"`
	AllowClipboard *bool `json:"allowClipboard,omitzero"`
	AllowAudio     *bool `json:"allowAudio,omitempty"`
}

func (u RemoteControlUpdate) Apply(v *store.RemoteControlSettings) {
	if u.Enabled != nil {
		v.Enabled = *u.Enabled
	}
	if u.AllowInput != nil {
		v.AllowInput = *u.AllowInput
	}
	if u.AllowClipboard != nil {
		v.AllowClipboard = *u.AllowClipboard
	}
	if u.AllowAudio != nil {
		v.AllowAudio = *u.AllowAudio
	}
}

// Nil leaves a field unchanged. An explicit empty string or array clears it.
type WANUpdate struct {
	Enabled        *bool     `json:"enabled,omitzero"`
	AllowOverlay   *bool     `json:"allowOverlay,omitzero"`
	CustomEndpoint *string   `json:"customEndpoint,omitzero"`
	SignalURL      *string   `json:"signalUrl,omitzero"`
	STUNServers    *[]string `json:"stunServers,omitzero"`
}

func (u WANUpdate) Apply(v *store.WANSettings) {
	if u.Enabled != nil {
		v.Enabled = *u.Enabled
	}
	if u.AllowOverlay != nil {
		v.AllowOverlay = *u.AllowOverlay
	}
	if u.CustomEndpoint != nil {
		v.CustomEndpoint = *u.CustomEndpoint
	}
	if u.SignalURL != nil {
		v.SignalURL = *u.SignalURL
	}
	if u.STUNServers != nil {
		v.STUNServers = *u.STUNServers
	}
}

type WANStatus struct {
	NATType            string                    `json:"natType"`
	SignalConnected    bool                      `json:"signalConnected"`
	LANAddresses       []string                  `json:"lanAddresses,omitempty"`
	HasGlobalIPv6      bool                      `json:"hasGlobalIpv6"`
	ObservedPublicIPv4 string                    `json:"observedPublicIpv4,omitempty"`
	SignalHealth       string                    `json:"signalHealth,omitempty"`
	P2PReady           bool                      `json:"p2pReady"`
	LastProbeUTC       string                    `json:"lastProbeUtc,omitempty"`
	Settings           store.WANSettings         `json:"settings"`
	Port               uint16                    `json:"port"`
	Endpoints          []netguard.RemoteEndpoint `json:"endpoints"`
	Firewall           netguard.FirewallInfo     `json:"firewall"`
}

type ID struct {
	ID string `json:"id"`
}

type AdminTrashItem struct {
	store.TrashTag
	FullPath             string `json:"fullPath"`
	Exists               bool   `json:"exists"`
	VersionMatches       bool   `json:"versionMatches"`
	CurrentSize          int64  `json:"currentSize,string"`
	CurrentMtimeUnixNano int64  `json:"currentMtimeUnixNano,string"`
	ReviewRef            string `json:"reviewRef"`
}

type RecycleRequest struct {
	IDs        []string          `json:"ids"`
	ReviewRefs map[string]string `json:"reviewRefs,omitzero"`
}

type RecycleResult struct {
	Recycled []string `json:"recycled"`
	Missing  []string `json:"missing"`
	Failed   []string `json:"failed"`
	Code     string   `json:"code,omitempty"`
}

type PruneResult struct {
	Pruned int `json:"pruned"`
}

var ErrAdmin = errors.New("local administration failed")

func DefaultDir() string {
	root, err := os.UserConfigDir()
	if err != nil {
		return ""
	}
	return filepath.Join(root, "Pane")
}

func loopback(addr string) bool {
	a, err := netip.ParseAddrPort(addr)
	return err == nil && a.Addr().IsLoopback() && a.Addr().Zone() == ""
}

type Server struct {
	http     *http.Server
	listener net.Listener
	path     string
	close    func() error
}

func Listen(dir, addr string, handler http.Handler) (*Server, error) {
	if !loopback(addr) || dir == "" || handler == nil {
		return nil, ErrAdmin
	}
	identity, err := crypto.NewIdentity()
	if err != nil {
		return nil, err
	}
	cert, err := identity.CertificateSource()
	if err != nil {
		return nil, err
	}
	listener, err := net.Listen("tcp", addr)
	if err != nil {
		return nil, err
	}
	record := endpoint{listener.Addr().String(), identity.Fingerprint(), crypto.Nonce()}
	data, err := crypto.Canonical(record)
	if err == nil {
		err = store.WriteAdmin(dir, data)
	}
	if err != nil {
		listener.Close()
		return nil, err
	}
	srv := &http.Server{
		ReadHeaderTimeout: 5 * time.Second, ReadTimeout: 10 * time.Second, IdleTimeout: 30 * time.Second, MaxHeaderBytes: 8192,
		ErrorLog:  log.New(io.Discard, "", 0),
		TLSConfig: &tls.Config{MinVersion: tls.VersionTLS13, SessionTicketsDisabled: true, GetCertificate: func(*tls.ClientHelloInfo) (*tls.Certificate, error) { return cert() }},
		Handler: http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Cache-Control", "no-store")
			method := http.MethodPost
			if r.URL.Path == "/trash" || r.URL.Path == "/wan/status" || r.URL.Path == "/update/status" {
				method = http.MethodGet
			}
			if r.TLS == nil || r.Method != method || !loopback(r.RemoteAddr) || r.Host != record.Address ||
				subtle.ConstantTimeCompare([]byte(r.Header.Get("Authorization")), []byte("Bearer "+record.Token)) != 1 {
				w.WriteHeader(http.StatusForbidden)
				return
			}
			// Reject oversize requests before dispatch, even for routes that
			// do not read the body. Only chunked bodies need pre-buffering.
			const limit = 64 << 10
			if r.ContentLength > limit {
				w.WriteHeader(http.StatusRequestEntityTooLarge)
				return
			}
			r.Body = http.MaxBytesReader(w, r.Body, limit)
			if r.ContentLength < 0 {
				data, err := io.ReadAll(r.Body)
				if err != nil {
					w.WriteHeader(http.StatusRequestEntityTooLarge)
					return
				}
				r.Body = io.NopCloser(bytes.NewReader(data))
			}
			handler.ServeHTTP(w, r)
		}),
	}
	s := &Server{http: srv, listener: listener, path: filepath.Join(dir, "admin.json")}
	s.close = sync.OnceValue(func() error {
		err := srv.Close()
		_ = listener.Close()
		return errors.Join(err, os.Remove(s.path))
	})
	return s, nil
}

func (s *Server) Serve() error { return s.http.ServeTLS(s.listener, "", "") }
func (s *Server) Close() error { return s.close() }

type Client struct {
	ep   endpoint
	http *http.Client
}

func Dial(dir string) (*Client, error) {
	if dir == "" {
		return nil, ErrAdmin
	}
	raw, err := store.ReadAdmin(dir)
	if err != nil {
		return nil, ErrAdmin
	}
	e, err := crypto.DecodeWire[endpoint](raw)
	if err != nil || !loopback(e.Address) || !crypto.ValidDigest(e.Pin) || !crypto.ValidNonce(e.Token) {
		return nil, ErrAdmin
	}
	// The per-start SPKI from the protected record authenticates the service
	// before sending the token, even if another user grabs a stale TCP port.
	tr := &http.Transport{Proxy: nil, TLSHandshakeTimeout: 5 * time.Second, TLSClientConfig: &tls.Config{
		MinVersion: tls.VersionTLS13, InsecureSkipVerify: true,
		VerifyConnection: func(state tls.ConnectionState) error {
			if len(state.PeerCertificates) != 1 || crypto.SHA256(state.PeerCertificates[0].RawSubjectPublicKeyInfo) != e.Pin {
				return ErrAdmin
			}
			return nil
		},
	}}
	return &Client{ep: e, http: &http.Client{Transport: tr, Timeout: 6 * time.Minute,
		CheckRedirect: func(*http.Request, []*http.Request) error { return ErrAdmin }}}, nil
}

func (c *Client) Close() { c.http.CloseIdleConnections() }

func (c *Client) UpdateShare(ctx context.Context, req ShareUpdateRequest) (store.Share, error) {
	var share store.Share
	err := c.Call(ctx, "share/update", req, &share)
	return share, err
}

func (c *Client) Update(ctx context.Context, action string) (updater.Status, error) {
	var status updater.Status
	var err error
	switch action {
	case "status":
		err = c.request(ctx, http.MethodGet, "update/status", nil, &status)
	case "check", "install":
		err = c.Call(ctx, "update/"+action, nil, &status)
	default:
		err = ErrAdmin
	}
	return status, err
}

func (c *Client) WANStatus(ctx context.Context) (WANStatus, error) {
	var status WANStatus
	err := c.request(ctx, http.MethodGet, "wan/status", nil, &status)
	return status, err
}

func (c *Client) ProbeWAN(ctx context.Context) (WANStatus, error) {
	var status WANStatus
	err := c.Call(ctx, "admin/wan/probe", nil, &status)
	return status, err
}

func (c *Client) UpdateWAN(ctx context.Context, req store.WANSettings) (WANStatus, error) {
	return c.PatchWAN(ctx, WANUpdate{&req.Enabled, &req.AllowOverlay, &req.CustomEndpoint, &req.SignalURL, &req.STUNServers})
}

func (c *Client) PatchWAN(ctx context.Context, req WANUpdate) (WANStatus, error) {
	var status WANStatus
	err := c.Call(ctx, "wan/update", req, &status)
	return status, err
}

func (c *Client) Call(ctx context.Context, cmd string, in, out any) error {
	if cmd == "trash" {
		return c.request(ctx, http.MethodGet, cmd, nil, out)
	}
	if in == nil {
		in = struct{}{}
	}
	b, err := json.Marshal(in)
	if err != nil {
		return err
	}
	return c.request(ctx, http.MethodPost, cmd, bytes.NewReader(b), out)
}

func (c *Client) request(ctx context.Context, method, cmd string, body io.Reader, out any) error {
	req, err := http.NewRequestWithContext(ctx, method, "https://"+c.ep.Address+"/"+cmd, body)
	if err != nil {
		return ErrAdmin
	}
	req.Header.Set("Authorization", "Bearer "+c.ep.Token)
	req.Header.Set("Content-Type", "application/json")
	resp, err := c.http.Do(req)
	if err != nil {
		return ErrAdmin
	}
	defer resp.Body.Close()
	raw, err := io.ReadAll(io.LimitReader(resp.Body, (4<<20)+1))
	if err != nil || len(raw) > 4<<20 || resp.StatusCode != http.StatusOK {
		return ErrAdmin
	}
	if out != nil {
		return json.Unmarshal(raw, out, json.RejectUnknownMembers(true))
	}
	return nil
}

func Read[T any](r *http.Request) (T, error) {
	data, err := io.ReadAll(r.Body)
	if err != nil {
		var empty T
		return empty, err
	}
	return crypto.DecodeWire[T](data)
}
func Reply(w http.ResponseWriter, value any, err error) {
	if err != nil {
		w.WriteHeader(http.StatusBadRequest)
		return
	}
	raw, err := json.Marshal(value)
	if err != nil {
		w.WriteHeader(http.StatusInternalServerError)
		return
	}
	w.Header().Set("Content-Type", "application/json")
	_, _ = w.Write(raw)
}
