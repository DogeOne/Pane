package pairing

import (
	"context"
	"crypto/tls"
	"io"
	"log"
	"net/http"
	"time"

	"pane/daemon/internal/crypto"
)

// Pairing messages use the control lane. The first request presents the QR
// invite, the phone ID and nonce as headers, and the phone SPKI via TLS. The
// host proof accompanies the challenge as a header. Only a complete response
// containing both signatures is accepted in the second request.
type envelope[T any] struct {
	Version   int    `json:"version"`
	MessageID string `json:"messageId"`
	RequestID string `json:"requestId"`
	Lane      string `json:"lane"`
	Payload   T      `json:"payload"`
}

func readMessage[T any](r *http.Request) (envelope[T], error) {
	data, err := io.ReadAll(io.LimitReader(r.Body, 16385))
	if err != nil || len(data) > 16384 {
		return envelope[T]{}, crypto.ErrWire
	}
	m, err := crypto.DecodeWire[envelope[T]](data)
	if err != nil || m.Version != 1 || m.Lane != "control" || !crypto.ValidID(m.MessageID) || !crypto.ValidID(m.RequestID) {
		return envelope[T]{}, crypto.ErrWire
	}
	return m, nil
}

func reply[T any](w http.ResponseWriter, id string, payload T) {
	data, err := crypto.Canonical(envelope[T]{1, crypto.Nonce(), id, "control", payload})
	if err != nil {
		w.WriteHeader(http.StatusInternalServerError)
		return
	}
	w.Header().Set("Content-Type", "application/json")
	w.Header().Set("Cache-Control", "no-store")
	w.Write(data)
}

// LANServer is a dedicated pairing listener. Unpaired clients can reach only
// the two operations below. The local callback must obtain the PC user's
// comparison and explicit approval, independently of the incoming payload.
func (h *Host) LANServer(approve func(context.Context, Comparison) (matched, confirmed bool)) (*http.Server, error) {
	return h.LANServerWithResult(approve, nil)
}

// finished lets the local UI distinguish approval from a committed pairing.
func (h *Host) LANServerWithResult(approve func(context.Context, Comparison) (matched, confirmed bool), finished func(Comparison, error)) (*http.Server, error) {
	if approve == nil {
		return nil, ErrApproval
	}
	cert, err := h.db.Identity().CertificateSource()
	if err != nil {
		return nil, err
	}
	protocols := new(http.Protocols)
	protocols.SetHTTP2(true)
	handler := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPost || r.ProtoMajor != 2 || r.TLS == nil || len(r.TLS.PeerCertificates) == 0 {
			w.WriteHeader(http.StatusForbidden)
			return
		}
		spki := r.TLS.PeerCertificates[0].RawSubjectPublicKeyInfo
		switch r.URL.Path {
		case "/pair/challenge":
			m, err := readMessage[Invite](r)
			if err != nil {
				break
			}
			c, proof, err := h.Challenge(m.Payload, r.Header.Get("Pane-Phone-Id"), r.Header.Get("Pane-Phone-Nonce"), spki)
			if err != nil {
				break
			}
			w.Header().Set("Pane-Host-Signature", proof)
			reply(w, m.RequestID, c)
			return
		case "/pair/response":
			m, err := readMessage[Response](r)
			if err != nil || m.Payload.Challenge.PhoneIdentityKey != crypto.Encode(spki) {
				break
			}
			display, err := h.VerifyResponse(m.Payload)
			if err != nil {
				break
			}
			matched, confirmed := approve(r.Context(), display)
			confirmation, err := h.Confirm(display, matched, confirmed && r.Context().Err() == nil)
			if finished != nil {
				finished(display, err)
			}
			if err != nil {
				break
			}
			reply(w, m.RequestID, confirmation)
			return
		}
		w.WriteHeader(http.StatusForbidden)
	})
	return &http.Server{
		Handler: handler, Protocols: protocols,
		ReadHeaderTimeout: 10 * time.Second, ReadTimeout: 15 * time.Second, IdleTimeout: lifetime,
		MaxHeaderBytes: 8192, ErrorLog: log.New(io.Discard, "", 0),
		TLSConfig: &tls.Config{
			MinVersion: tls.VersionTLS13, ClientAuth: tls.RequireAnyClientCert, SessionTicketsDisabled: true,
			NextProtos:     []string{"h2"},
			GetCertificate: func(*tls.ClientHelloInfo) (*tls.Certificate, error) { return cert() },
		},
	}, nil
}
