package pairing

import (
	"bytes"
	"context"
	"crypto/tls"
	"crypto/x509"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"pane/daemon/internal/crypto"
	"pane/daemon/internal/store"
)

type deliveryWriter struct {
	*httptest.ResponseRecorder
	writeErr, flushErr error
	short, flushed     bool
}

func (w *deliveryWriter) Write(data []byte) (int, error) {
	if w.writeErr != nil {
		return 0, w.writeErr
	}
	if w.short {
		return len(data) - 1, nil
	}
	return w.ResponseRecorder.Write(data)
}

func (w *deliveryWriter) FlushError() error {
	w.flushed = true
	return w.flushErr
}

func pairingRequest(t *testing.T, key *crypto.Identity, op string, payload any) *http.Request {
	t.Helper()
	data, err := crypto.Canonical(envelope[any]{1, "m", "r", "control", payload})
	check(t, err)
	r := httptest.NewRequest(http.MethodPost, "https://127.0.0.1/pair/"+op, bytes.NewReader(data))
	r.ProtoMajor = 2
	r.TLS = &tls.ConnectionState{Version: tls.VersionTLS13, NegotiatedProtocol: "h2",
		PeerCertificates: []*x509.Certificate{{RawSubjectPublicKeyInfo: key.SPKI()}}}
	return r
}

func signedRequest(t *testing.T, key *crypto.Identity, op, digest string) *http.Request {
	t.Helper()
	return pairingRequest(t, key, op, pairingProof{"pairing_" + op, digest, key.Sign([]byte("pane/v1/pairing/" + op + "\x00" + digest))})
}

func TestConfirmationDelivery(t *testing.T) {
	failure := errors.New("delivery interrupted")
	for _, mode := range []string{"legacy", "negotiated"} {
		for _, phase := range []string{"success", "write", "short", "flush"} {
			t.Run(mode+"/"+phase, func(t *testing.T) {
				h, key, _ := setup(t)
				phone, challenge, proof := start(t, h, key, "phone")
				response, display, err := phone.Respond(challenge, proof, h.now())
				check(t, err)
				req := pairingRequest(t, key, "response", response)
				if mode == "negotiated" {
					req.Header.Set(ackHeader, "1")
				}
				w := &deliveryWriter{ResponseRecorder: httptest.NewRecorder()}
				var want error
				switch phase {
				case "write":
					w.writeErr, want = failure, failure
				case "short":
					w.short, want = true, io.ErrShortWrite
				case "flush":
					w.flushErr, want = failure, failure
				}
				calls := 0
				server, err := h.LANServerWithResult(func(context.Context, Comparison) (bool, bool) {
					return true, true
				}, func(got Comparison, err error) {
					calls++
					if got != display || err != want || w.flushed != (phase == "success" || phase == "flush") {
						t.Fatal("incorrect completion", got, err, w.flushed)
					}
				})
				check(t, err)
				server.Handler.ServeHTTP(w, req)
				if calls != 1 {
					t.Fatal("missing or duplicate completion", calls)
				}
				_, err = h.db.Peer("phone")
				if mode == "legacy" {
					check(t, err)
					if w.Header().Get(ackHeader) != "" {
						t.Fatal("unexpected negotiation")
					}
					return
				}
				if !errors.Is(err, store.ErrInactive) || w.Header().Get(ackHeader) != "required" {
					t.Fatal("provisional peer admitted or missing ack header", err)
				}
				recovered := httptest.NewRecorder()
				server.Handler.ServeHTTP(recovered, signedRequest(t, key, "recover", display.TranscriptDigest))
				m, err := crypto.DecodeWire[envelope[Confirmation]](recovered.Body.Bytes())
				check(t, err)
				if recovered.Header().Get(ackHeader) != "required" || m.Payload != display.confirmed() {
					t.Fatal("lost approval", m)
				}
				// Simulate a real ack write failure after commit.
				lost := &deliveryWriter{ResponseRecorder: httptest.NewRecorder(), writeErr: failure}
				server.Handler.ServeHTTP(lost, signedRequest(t, key, "ack", display.TranscriptDigest))
				again := httptest.NewRecorder()
				server.Handler.ServeHTTP(again, signedRequest(t, key, "recover", display.TranscriptDigest))
				if again.Code != 200 || again.Header().Get(ackHeader) != "committed" || calls != 1 {
					t.Fatal("lost receipt or repeated local completion", again.Code, calls)
				}
			})
		}
	}
}

func TestRecoveryDeadlineRevocationAndCancellation(t *testing.T) {
	for _, mode := range []string{"expiry", "receipt expiry", "revoke", "reject", "cancel"} {
		t.Run(mode, func(t *testing.T) {
			h, key, _ := setup(t)
			now := time.Now()
			h.now = func() time.Time { return now }
			phone, challenge, proof := start(t, h, key, "phone")
			response, display, err := phone.Respond(challenge, proof, now)
			check(t, err)
			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()
			negative := mode == "reject" || mode == "cancel"
			old := crypto.SHA256([]byte("previous exchange"))
			if negative {
				check(t, h.db.StageProvisionalPairing("phone", key.SPKI(), bytes.Repeat([]byte{1}, 32), old, "123456", now, now.Add(recoveryWindow)))
			}
			done := false
			server, err := h.LANServerWithResult(func(context.Context, Comparison) (bool, bool) {
				if mode == "cancel" {
					cancel()
				}
				return true, mode != "reject"
			}, func(got Comparison, err error) {
				done = true
				if got != display || negative && err != ErrApproval || !negative && err != nil {
					t.Fatal("wrong completion", got, err)
				}
			})
			check(t, err)
			req := pairingRequest(t, key, "response", response).WithContext(ctx)
			req.Header.Set(ackHeader, "1")
			rec := httptest.NewRecorder()
			server.Handler.ServeHTTP(rec, req)
			if !done || negative && rec.Code != 403 || !negative && rec.Code != 200 {
				t.Fatal(done, rec.Code)
			}
			call := func(op, digest string, want int) {
				t.Helper()
				w := httptest.NewRecorder()
				server.Handler.ServeHTTP(w, signedRequest(t, key, op, digest))
				if w.Code != want {
					t.Fatal(op, w.Code)
				}
			}
			switch mode {
			case "expiry", "receipt expiry":
				if mode == "receipt expiry" {
					call("ack", display.TranscriptDigest, 200)
				}
				now = now.Add(10*time.Minute - time.Nanosecond)
				call("recover", display.TranscriptDigest, 200)
				now = now.Add(time.Nanosecond)
			case "revoke":
				check(t, h.db.RevokeDevice("phone"))
			case "reject", "cancel":
				call("recover", old, 403)
				call("ack", old, 403)
			}
			call("recover", display.TranscriptDigest, 403)
			call("ack", display.TranscriptDigest, 403)
			_, err = h.db.Peer("phone")
			if mode == "receipt expiry" {
				check(t, err)
			} else if !errors.Is(err, store.ErrInactive) {
				t.Fatal(err)
			}
		})
	}
}
