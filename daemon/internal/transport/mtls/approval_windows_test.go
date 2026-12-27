package mtls

import (
	"database/sql"
	"errors"
	"strings"
	"testing"
	"time"

	"connect/daemon/internal/crypto"
	"connect/daemon/internal/signaling"
	"connect/daemon/internal/store/storetest"
)

func TestMachineScopedPeerRequiresHostApproval(t *testing.T) {
	f := start(t)
	host := f.db.Identity().Fingerprint()
	peer, err := crypto.NewIdentity()
	check(t, err)
	sealed := storetest.MachineSeal(t, "pair/pc/"+host+"/phone/"+peer.Fingerprint())
	db, err := sql.Open("sqlite", f.path)
	check(t, err)
	defer db.Close()
	_, err = db.Exec("INSERT INTO devices(device_id,public_spki,fingerprint,sealed_secret,paired_at,status) VALUES('phone',?,?,?,?,'active')", peer.SPKI(), peer.Fingerprint(), sealed, time.Now().UnixNano())
	check(t, err)
	denied := func(op string, err error) {
		t.Helper()
		if !errors.Is(err, crypto.ErrProtection) {
			t.Errorf("%s did not reject missing approval: %v", op, err)
		}
	}
	_, err = f.db.Peer("phone")
	denied("Peer", err)
	_, err = f.db.PeerBySPKI(peer.SPKI())
	denied("PeerBySPKI", err)
	key, err := f.db.PairingKey("phone")
	clear(key)
	denied("PairingKey", err)
	release, err := f.db.Track("phone", func() {})
	if release != nil {
		release()
	}
	denied("Track", err)

	now := time.Now().UTC()
	content := signaling.Content{
		Kind: "offer", SessionID: "session", SenderDeviceID: "phone", RecipientDeviceID: "pc",
		SenderRole: signaling.Initiator, RecipientRole: signaling.Responder,
		Nonce: crypto.Nonce(), OfferNonce: crypto.Nonce(),
		IssuedAt: now.Format(time.RFC3339Nano), ExpiresAt: now.Add(time.Minute).Format(time.RFC3339Nano),
		DTLSFingerprints: []signaling.Fingerprint{{Algorithm: "sha-256", Value: strings.Repeat("ab", 32)}},
		SDP:              "v=0\r\no=- 1 1 IN IP4 127.0.0.1\r\ns=-\r\nt=0 0\r\nm=application 9 UDP/DTLS/SCTP webrtc-datachannel\r\nc=IN IP4 0.0.0.0\r\na=mid:data\r\na=fingerprint:sha-256 " + strings.Repeat("AB:", 31) + "AB\r\n",
	}
	data, err := crypto.Canonical(content)
	check(t, err)
	wire, err := crypto.Canonical(signaling.SignedSignal{Kind: "signed_signal", Content: content, Signature: peer.Sign(data)})
	check(t, err)
	svc := signaling.NewService(f.db)
	_, err = svc.Verify("phone", wire)
	denied("signaling.Verify", err)
	cfg, err := ClientTLSConfig(peer, host)
	check(t, err)
	f.expectRejectedHandshake(t, cfg)
	f.expectDenied(t, client(t, cfg))
	t.Log("machine-scoped envelope decrypted, unapproved peer denied by store, signaling and mTLS")

	// The same key and signed offer work after a genuine local approval.
	_, err = db.Exec("DELETE FROM devices WHERE device_id='phone'")
	check(t, err)
	secret, err := crypto.Decode(crypto.Nonce())
	check(t, err)
	defer clear(secret)
	check(t, f.db.Pair("phone", peer.SPKI(), secret, now))
	_, err = svc.Verify("phone", wire)
	check(t, err)
	f.expectDevice(t, client(t, cfg), "phone")
}
