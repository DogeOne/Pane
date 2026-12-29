package server

import (
	"bytes"
	"encoding/json/v2"
	"net/http"
	"testing"
	"time"

	"pane/daemon/internal/admin"
	"pane/daemon/internal/crypto"
	"pane/daemon/internal/pairing"
	"pane/daemon/internal/scheduler"
)

// The negotiated proofs are private to the pairing listener. They are not
// business scheduler messages or additions to the shared v1 schemas.
func (p *phoneClient) postProof(role string, proof map[string]string, out any, status int) http.Header {
	p.t.Helper()
	id := crypto.Nonce()
	payload, err := crypto.Canonical(proof)
	must(p.t, err)
	request, err := crypto.Canonical(scheduler.Message{Version: 1, MessageID: crypto.Nonce(), RequestID: id, Lane: "control", Payload: payload})
	must(p.t, err)
	body, headers := p.do("POST", "/pair/"+role, request, nil, status)
	if out != nil {
		m, err := crypto.DecodeWire[scheduler.Message](body)
		must(p.t, err)
		if m.Version != 1 || m.Lane != "control" || !crypto.ValidID(m.MessageID) || m.RequestID != id {
			p.t.Fatal("invalid pairing reply")
		}
		must(p.t, json.Unmarshal(m.Payload, out, json.RejectUnknownMembers(true)))
	}
	return headers
}

func TestInterruptedPairingHTTP2(t *testing.T) {
	s, a, _ := remoteHost(t)
	key, err := crypto.NewIdentity()
	must(t, err)
	other, err := crypto.NewIdentity()
	must(t, err)
	const header = "Pane-Pairing-Ack"
	r := approvePhone(t, s, a, "phone", key, "", http.Header{header: {"1"}})
	digest := r.display.TranscriptDigest
	want := pairing.Confirmation{Kind: "sas_confirmation", TranscriptDigest: digest, SAS: r.display.SAS, SASMatched: true, HostConfirmed: true}
	if r.header.Get(header) != "required" || r.confirm != want {
		t.Fatal(r.header, r.confirm)
	}
	business := connect(t, s.businessListener, key, r.pin)
	business.reject() // certificate rejected during TLS, before any business HTTP bytes
	proof := func(k *crypto.Identity, role string) map[string]string {
		return map[string]string{"kind": "pairing_" + role, "transcriptDigest": digest,
			"phoneSignature": k.Sign([]byte("pane/v1/pairing/" + role + "\x00" + digest))}
	}
	p := connect(t, s.pairListener, key, r.pin)
	q := connect(t, s.pairListener, other, r.pin)
	for _, role := range []string{"ack", "recover"} {
		bad := proof(key, role)
		bad["phoneSignature"] = key.Sign([]byte(digest))
		p.postProof(role, bad, nil, 403)
		q.postProof(role, proof(key, role), nil, 403)
		q.postProof(role, proof(other, role), nil, 403)
	}
	wrongRole := proof(key, "recover")
	wrongRole["kind"] = "pairing_ack"
	p.postProof("ack", wrongRole, nil, 403)
	extra := proof(key, "ack")
	extra["deviceId"] = "phone"
	p.postProof("ack", extra, nil, 403)
	recoverOnNewConnection := func(state string) pairing.Confirmation {
		t.Helper()
		p.http.CloseIdleConnections()
		p = connect(t, s.pairListener, key, r.pin)
		var confirm pairing.Confirmation
		h := p.postProof("recover", proof(key, "recover"), &confirm, 200)
		if h.Get(header) != state || confirm != want {
			t.Fatal(h, confirm)
		}
		return confirm
	}
	// The phone discards the original response and uses only recovery to finish.
	secret, err := r.phone.Finish(recoverOnNewConnection("required"), time.Now())
	must(t, err)
	business.reject()
	p.postProof("ack", proof(key, "ack"), nil, 200) // lost reply
	business.raw("GET", "diagnostics", nil, nil, 200)
	recoverOnNewConnection("committed")
	var result struct {
		Kind             string `json:"kind"`
		TranscriptDigest string `json:"transcriptDigest"`
		Committed        bool   `json:"committed"`
	}
	p.postProof("ack", proof(key, "ack"), &result, 200)
	if result.Kind != "pairing_ack_result" || !result.Committed || result.TranscriptDigest != digest {
		t.Fatal(result)
	}
	if stored, err := s.db.PairingKey("phone"); err != nil || !bytes.Equal(stored, secret) {
		t.Fatal("recovered phone and host keys disagree", err)
	}
	// A legacy phone can still pair immediately and survives the first revoke.
	pin, _ := pairPhone(t, s, a, "other", other, "")
	second := connect(t, s.businessListener, other, pin)
	second.raw("GET", "diagnostics", nil, nil, 200)
	must(t, a.Call(t.Context(), "revoke", admin.ID{ID: "phone"}, nil))
	for _, role := range []string{"recover", "ack"} {
		p.postProof(role, proof(key, role), nil, 403)
	}
	connect(t, s.businessListener, key, r.pin).reject()
	second.raw("GET", "diagnostics", nil, nil, 200)
}
