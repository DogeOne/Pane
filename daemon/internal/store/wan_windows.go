package store

import (
	"database/sql"
	"errors"
	"net"
	"net/netip"
	"regexp"
	"strconv"
	"strings"
	"time"

	"pane/daemon/internal/crypto"
)

type WANSettings struct {
	Enabled        bool   `json:"enabled"`
	AllowOverlay   bool   `json:"allowOverlay"`
	CustomEndpoint string `json:"customEndpoint"`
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
	err := s.db.QueryRow("SELECT enabled,allow_overlay,custom_endpoint FROM wan_settings WHERE id=1").
		Scan(&w.Enabled, &w.AllowOverlay, &w.CustomEndpoint)
	if errors.Is(err, sql.ErrNoRows) {
		return WANSettings{}, nil
	}
	if err != nil {
		return WANSettings{}, err
	}
	if !ValidWANEndpoint(w.CustomEndpoint) {
		return WANSettings{}, crypto.ErrWire
	}
	return w, nil
}

func (s *Store) SetWANSettings(w WANSettings) (WANSettings, error) {
	if !ValidWANEndpoint(w.CustomEndpoint) {
		return WANSettings{}, crypto.ErrWire
	}
	_, err := s.db.Exec(`INSERT INTO wan_settings(id,enabled,allow_overlay,custom_endpoint,updated_at)
        VALUES(1,?,?,?,?) ON CONFLICT(id) DO UPDATE SET enabled=excluded.enabled,
        allow_overlay=excluded.allow_overlay,custom_endpoint=excluded.custom_endpoint,updated_at=excluded.updated_at`,
		w.Enabled, w.AllowOverlay, w.CustomEndpoint, time.Now().UTC().Format(time.RFC3339Nano))
	if err != nil {
		return WANSettings{}, err
	}
	return w, nil
}
