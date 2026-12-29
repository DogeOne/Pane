package store

import (
	"database/sql"
	"encoding/json/v2"
	"errors"
	"net"
	"net/netip"
	"net/url"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"time"

	"pane/daemon/internal/crypto"
	"pane/daemon/internal/stun"
)

type WANSettings struct {
	Enabled        bool     `json:"enabled"`
	AllowOverlay   bool     `json:"allowOverlay"`
	CustomEndpoint string   `json:"customEndpoint"`
	SignalURL      string   `json:"signalUrl,omitempty"`
	STUNServers    []string `json:"stunServers,omitempty"`
}

func (w WANSettings) Equal(v WANSettings) bool {
	return w.Enabled == v.Enabled && w.AllowOverlay == v.AllowOverlay && w.CustomEndpoint == v.CustomEndpoint &&
		w.SignalURL == v.SignalURL && slices.Equal(w.STUNServers, v.STUNServers)
}

// Accept an origin only. Never leak mailbox IDs to a redirect, URL credential
// handler or arbitrary plaintext network hop.
func ValidSignalURL(raw string) bool {
	if raw == "" {
		return true
	}
	u, err := url.Parse(raw)
	if err != nil || len(raw) > 512 || u.User != nil || u.Hostname() == "" || u.RawPath != "" || u.Path != "" && u.Path != "/" || strings.ContainsAny(raw, "?#%\\") || strings.HasSuffix(u.Host, ":") {
		return false
	}
	host := u.Hostname()
	if u.Scheme != "https" && !(u.Scheme == "http" && (host == "127.0.0.1" || host == "::1")) {
		return false
	}
	port := u.Port()
	if port != "" {
		n, err := strconv.ParseUint(port, 10, 16)
		if err != nil || n == 0 || net.JoinHostPort(host, port) != u.Host {
			return false
		}
	}
	if ip, err := netip.ParseAddr(host); err == nil {
		return ip.Is6() == strings.HasPrefix(u.Host, "[") && !ip.Unmap().IsMulticast() && !ip.Unmap().IsUnspecified()
	}
	return !strings.HasPrefix(u.Host, "[") && len(host) <= 253 && strings.Trim(host, "0123456789.") != "" && (wanHostname.MatchString(host) || host == "localhost")
}

func (w WANSettings) Valid() bool {
	if !ValidWANEndpoint(w.CustomEndpoint) || !ValidSignalURL(w.SignalURL) || len(w.STUNServers) > 4 {
		return false
	}
	for _, server := range w.STUNServers {
		if _, err := stun.Address(server); err != nil {
			return false
		}
	}
	return true
}

var wanHostname = regexp.MustCompile(`^[A-Za-z0-9]([A-Za-z0-9-]{0,61}[A-Za-z0-9])?(\.[A-Za-z0-9]([A-Za-z0-9-]{0,61}[A-Za-z0-9])?)+$`)

// Validate the authority without resolving user-supplied names. Keep the
// external port intact: a router may map it to a different listener port.
func ValidWANEndpoint(endpoint string) bool {
	if endpoint == "" {
		return true
	}
	host, port, err := net.SplitHostPort(endpoint)
	if err != nil || net.JoinHostPort(host, port) != endpoint {
		return false
	}
	n, err := strconv.ParseUint(port, 10, 16)
	if err != nil || n == 0 || port[0] == '0' {
		return false
	}
	if ip, err := netip.ParseAddr(host); err == nil {
		if ip.Zone() != "" {
			return false
		}
		ip = ip.Unmap()
		return !ip.IsLoopback() && !ip.IsUnspecified() && !ip.IsMulticast()
	}
	// Do not reinterpret a malformed numeric IPv4 address as a DNS name.
	return len(host) <= 253 && strings.Trim(host, "0123456789.") != "" && wanHostname.MatchString(host)
}

func (s *Store) WANSettings() (WANSettings, error) {
	var w WANSettings
	var servers string
	err := s.db.QueryRow(`SELECT enabled,allow_overlay,custom_endpoint,
        coalesce(signal_url,''),coalesce(stun_servers,'[]')
        FROM wan_settings LEFT JOIN wan_signaling USING(id) WHERE id=1`).
		Scan(&w.Enabled, &w.AllowOverlay, &w.CustomEndpoint, &w.SignalURL, &servers)
	if errors.Is(err, sql.ErrNoRows) {
		return WANSettings{}, nil
	}
	if err != nil {
		return WANSettings{}, err
	}
	if json.Unmarshal([]byte(servers), &w.STUNServers) != nil || !w.Valid() {
		return WANSettings{}, crypto.ErrWire
	}
	return w, nil
}

func (s *Store) SetWANSettings(w WANSettings) (WANSettings, error) {
	if !w.Valid() {
		return WANSettings{}, crypto.ErrWire
	}
	servers, err := json.Marshal(w.STUNServers)
	if err != nil {
		return WANSettings{}, err
	}
	tx, err := s.db.Begin()
	if err != nil {
		return WANSettings{}, err
	}
	defer tx.Rollback()
	_, err = tx.Exec(`INSERT INTO wan_settings(id,enabled,allow_overlay,custom_endpoint,updated_at)
        VALUES(1,?,?,?,?) ON CONFLICT(id) DO UPDATE SET enabled=excluded.enabled,
        allow_overlay=excluded.allow_overlay,custom_endpoint=excluded.custom_endpoint,updated_at=excluded.updated_at`,
		w.Enabled, w.AllowOverlay, w.CustomEndpoint, time.Now().UTC().Format(time.RFC3339Nano))
	if err != nil {
		return WANSettings{}, err
	}
	if _, err = tx.Exec("INSERT OR REPLACE INTO wan_signaling VALUES(1,?,?)", w.SignalURL, string(servers)); err != nil {
		return WANSettings{}, err
	}
	if err = tx.Commit(); err != nil {
		return WANSettings{}, err
	}
	w.STUNServers = slices.Clone(w.STUNServers)
	return w, nil
}
