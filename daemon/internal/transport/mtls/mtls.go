// Package mtls exposes only authenticated HTTP/2 to business handlers.
package mtls

import (
	"context"
	"crypto/tls"
	"errors"
	"io"
	"log"
	"net"
	"net/http"
	"time"

	"pane/daemon/internal/crypto"
	"pane/daemon/internal/store"
)

var ErrHostKeyChanged = errors.New("unexpected host key, re-pair required")
var errHandshake = errors.New("invalid Pane TLS peer")

// Binding is local policy evidence from the handshake, never a peer assertion.
type Binding struct {
	Kind                          string `json:"kind"`
	DeviceID                      string `json:"deviceId"`
	PairedIdentityFingerprint     string `json:"pairedIdentityFingerprint"`
	PeerCertificateKeyFingerprint string `json:"peerCertificateKeyFingerprint"`
	MutualVerification            bool   `json:"mutualVerification"`
}

type connKey struct{}
type peerKey struct{}

func Peer(ctx context.Context) (Binding, bool) {
	b, ok := ctx.Value(peerKey{}).(Binding)
	return b, ok
}

func leafSPKI(cs tls.ConnectionState) ([]byte, error) {
	if cs.Version != tls.VersionTLS13 || cs.NegotiatedProtocol != "h2" || len(cs.PeerCertificates) == 0 {
		return nil, errHandshake
	}
	leaf := cs.PeerCertificates[0]
	now := time.Now()
	if now.Before(leaf.NotBefore) || !now.Before(leaf.NotAfter) {
		return nil, errHandshake
	}
	return leaf.RawSubjectPublicKeyInfo, nil
}

// ClientTLSConfig replaces PKI/hostname validation with the exact trusted
// identity pin. Never source the pin from the discovered address or server.
func ClientTLSConfig(identity *crypto.Identity, hostPin string) (*tls.Config, error) {
	if !crypto.ValidDigest(hostPin) {
		return nil, ErrHostKeyChanged
	}
	cert, err := identity.CertificateSource()
	if err != nil {
		return nil, err
	}
	return &tls.Config{
		MinVersion: tls.VersionTLS13, NextProtos: []string{"h2"},
		GetClientCertificate:   func(*tls.CertificateRequestInfo) (*tls.Certificate, error) { return cert() },
		SessionTicketsDisabled: true,
		InsecureSkipVerify:     true, // Custom trust anchor checked on every handshake below.
		VerifyConnection: func(cs tls.ConnectionState) error {
			spki, err := leafSPKI(cs)
			if err != nil {
				return err
			}
			if crypto.SHA256(spki) != hostPin {
				return ErrHostKeyChanged
			}
			_, err = crypto.ParseIdentity(spki)
			return err
		},
	}, nil
}

type Server struct {
	db   *store.Store
	http *http.Server
}

// Each TLS configuration closes over exactly one raw TCP connection. Track
// the socket during verification, including idle connections with no streams.
type listener struct {
	net.Listener
	server *Server
}

type connection struct {
	net.Conn
	binding Binding
	release func()
	life    context.Context
	cancel  context.CancelFunc
}

// Link is the lifetime of the authenticated socket, shared by all its
// streams. A request's own context ends too soon for playback sessions.
func Link(ctx context.Context) (net.Conn, context.Context) {
	c := ctx.Value(connKey{}).(*connection)
	return c.Conn, c.life
}

func (l listener) Accept() (net.Conn, error) {
	raw, err := l.Listener.Accept()
	if err != nil {
		return nil, err
	}
	conn := &connection{Conn: raw}
	conn.life, conn.cancel = context.WithCancel(context.Background())
	cfg := l.server.http.TLSConfig.Clone()
	cfg.VerifyConnection = func(cs tls.ConnectionState) error {
		spki, err := leafSPKI(cs)
		if err != nil {
			return err
		}
		peer, err := l.server.db.PeerBySPKI(spki)
		if err != nil {
			return err
		}
		// Close the raw socket on revoke. A TLS close_notify write could
		// otherwise block on a peer that has stopped reading.
		release, err := l.server.db.Track(peer.ID, func() { raw.Close() })
		if err != nil {
			return err
		}
		conn.release = release
		conn.binding = Binding{"mtls_binding", peer.ID, peer.Fingerprint, crypto.SHA256(spki), true}
		return nil
	}
	return tls.Server(conn, cfg), nil
}

func NewServer(db *store.Store, handler http.Handler) (*Server, error) {
	if handler == nil {
		return nil, errors.New("missing business handler")
	}
	cert, err := db.Identity().CertificateSource()
	if err != nil {
		return nil, err
	}
	protocols := new(http.Protocols)
	protocols.SetHTTP2(true)
	srv := &http.Server{
		TLSConfig: &tls.Config{
			MinVersion: tls.VersionTLS13, ClientAuth: tls.RequireAnyClientCert,
			NextProtos: []string{"h2"}, SessionTicketsDisabled: true,
			GetCertificate: func(*tls.ClientHelloInfo) (*tls.Certificate, error) { return cert() },
		},
		Protocols: protocols, HTTP2: &http.HTTP2Config{MaxConcurrentStreams: 32},
		ReadHeaderTimeout: 10 * time.Second, IdleTimeout: 2 * time.Minute, MaxHeaderBytes: 16 << 10,
		ErrorLog: log.New(io.Discard, "", 0), // net/http's handshake log includes private addresses.
		ConnContext: func(ctx context.Context, c net.Conn) context.Context {
			return context.WithValue(ctx, connKey{}, c.(*tls.Conn).NetConn().(*connection))
		},
		ConnState: func(c net.Conn, state http.ConnState) {
			if state == http.StateClosed || state == http.StateHijacked {
				conn := c.(*tls.Conn).NetConn().(*connection)
				conn.cancel()
				if release := conn.release; release != nil {
					release()
				}
			}
		},
		Handler: http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			conn, ok := r.Context().Value(connKey{}).(*connection)
			if !ok || r.TLS == nil || r.ProtoMajor != 2 || !conn.binding.MutualVerification {
				panic(http.ErrAbortHandler)
			}
			// Each multiplexed request has its own cancellation and a fresh
			// database check serialized with RevokeDevice.
			ctx, cancel := context.WithCancel(context.WithValue(r.Context(), peerKey{}, conn.binding))
			defer cancel()
			release, err := db.Track(conn.binding.DeviceID, cancel)
			if err != nil {
				panic(http.ErrAbortHandler)
			}
			defer release()
			if ctx.Err() != nil {
				panic(http.ErrAbortHandler)
			}
			handler.ServeHTTP(w, r.WithContext(ctx))
		}),
	}
	return &Server{db: db, http: srv}, nil
}

func (s *Server) Serve(l net.Listener) error   { return s.http.Serve(listener{l, s}) }
func (s *Server) Close() error                 { return s.http.Close() }
func (s *Server) RevokeDevice(id string) error { return s.db.RevokeDevice(id) }
