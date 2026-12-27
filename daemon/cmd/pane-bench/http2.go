package main

import (
	"bytes"
	"crypto/tls"
	"errors"
	"io"
	"log"
	"net/http"
	"net/http/httptest"
	"sync"
	"sync/atomic"

	"pane/daemon/internal/crypto"
	"pane/daemon/internal/scheduler"
	"pane/daemon/internal/transport/mtls"
)

func (b *benchmark) http2() (link, error) {
	client, err := crypto.NewIdentity()
	if err != nil {
		return link{}, err
	}
	host, err := crypto.NewIdentity()
	if err != nil {
		return link{}, err
	}
	leaf, err := host.MTLSCertificate()
	if err != nil {
		return link{}, err
	}
	cfg, err := mtls.ClientTLSConfig(client, host.Fingerprint())
	if err != nil {
		return link{}, err
	}

	server := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.ProtoMajor != 2 || r.TLS == nil {
			http.Error(w, "transport", 400)
			return
		}
		if r.URL.Path == "/warm" {
			return
		}
		raw, err := io.ReadAll(io.LimitReader(r.Body, scheduler.MaxMessage+1))
		if err != nil {
			b.fail(err)
			return
		}
		reply, err := b.receive(raw)
		if err != nil {
			b.fail(err)
			return
		}
		if len(reply) > 0 {
			w.Write(reply)
		}
	}))
	server.Config.ErrorLog = log.New(io.Discard, "", 0)
	server.EnableHTTP2 = true
	server.TLS = &tls.Config{
		Certificates: []tls.Certificate{leaf}, MinVersion: tls.VersionTLS13, ClientAuth: tls.RequireAnyClientCert,
		VerifyConnection: func(cs tls.ConnectionState) error {
			if cs.NegotiatedProtocol != "h2" || len(cs.PeerCertificates) == 0 ||
				crypto.SHA256(cs.PeerCertificates[0].RawSubjectPublicKeyInfo) != client.Fingerprint() {
				return errors.New("client identity mismatch")
			}
			return nil
		},
	}
	server.StartTLS()
	transport := &http.Transport{TLSClientConfig: cfg, ForceAttemptHTTP2: true, MaxConnsPerHost: 1}
	var pending atomic.Int64
	var work sync.WaitGroup
	closeLink := func() { work.Wait(); transport.CloseIdleConnections(); server.Close() }
	request := func(path string, raw []byte) error {
		req, err := http.NewRequestWithContext(b.ctx, "POST", server.URL+path, bytes.NewReader(raw))
		if err != nil {
			return err
		}
		resp, err := transport.RoundTrip(req)
		if err != nil {
			return err
		}
		defer resp.Body.Close()
		if resp.StatusCode != 200 || resp.ProtoMajor != 2 {
			return errors.New("HTTP/2 required")
		}
		reply, err := io.ReadAll(resp.Body)
		if err == nil && len(reply) > 0 {
			err = b.pong(reply)
		}
		return err
	}
	if err := request("/warm", nil); err != nil {
		closeLink()
		return link{}, err
	}
	// The application-level analogue of bufferedAmount is bytes dispatched
	// on HTTP/2 streams whose responses have yet to complete.
	return link{send: func(data []byte) error {
		n := int64(len(data))
		pending.Add(n)
		work.Go(func() {
			err := request("/", data)
			if left := pending.Add(-n); left <= low && left+n > low {
				b.lowWater()
			}
			b.fail(err)
		})
		return nil
	}, buffered: func() uint64 { return uint64(pending.Load()) }, close: closeLink}, nil
}
