package signaling

import (
	"bytes"
	"context"
	"encoding/json/v2"
	"fmt"
	"io"
	"net"
	"net/http"
	"strings"
	"time"

	"pane/daemon/internal/crypto"
	"pane/daemon/internal/signalrelay"
	"pane/daemon/internal/store"
)

// Mailbox belongs to one paired device and one relay origin. The caller
// selects the A1 epoch and owns polling so a single cursor can serve both
// rendezvous and active WebRTC negotiations.
type Mailbox struct {
	db           *store.Store
	peer, origin string
	http         *http.Client
}

func NewMailbox(db *store.Store, peer, origin string) (*Mailbox, error) {
	if !crypto.ValidID(peer) || origin == "" || !store.ValidSignalURL(origin) {
		return nil, crypto.ErrWire
	}
	client := &http.Client{
		Transport: &http.Transport{
			DialContext:       (&net.Dialer{Timeout: 5 * time.Second}).DialContext,
			ForceAttemptHTTP2: true, IdleConnTimeout: 45 * time.Second,
			MaxResponseHeaderBytes: 8192, TLSHandshakeTimeout: 5 * time.Second,
		},
		CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
	}
	return &Mailbox{db, peer, strings.TrimSuffix(origin, "/"), client}, nil
}
func (m *Mailbox) Close() { m.http.CloseIdleConnections() }

func (m *Mailbox) Channel(hostID string, now time.Time) (string, error) {
	phoneID := m.peer
	if hostID == m.peer {
		phoneID = m.db.LocalID()
	} else if hostID != m.db.LocalID() {
		return "", ErrDirection
	}
	key, err := m.db.PairingKey(m.peer)
	if err != nil {
		return "", err
	}
	defer clear(key)
	ch, err := DeriveChannel(key, hostID, phoneID, EpochSeconds, now.Unix()/EpochSeconds)
	return ch.ChannelID, err
}

func (m *Mailbox) request(ctx context.Context, channel, query string, data []byte, reply any) error {
	if !signalrelay.ValidChannel(channel) || len(data) > signalrelay.MaxBody {
		return crypto.ErrWire
	}
	method, status := http.MethodGet, http.StatusOK
	if data != nil {
		method, status = http.MethodPost, http.StatusCreated
	}
	req, err := http.NewRequestWithContext(ctx, method, m.origin+"/v1/signal/channels/"+channel+"/messages"+query, bytes.NewReader(data))
	if err != nil {
		return err
	}
	if data != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	res, err := m.http.Do(req)
	if err != nil {
		return err
	}
	defer res.Body.Close()
	if res.StatusCode != status {
		return fmt.Errorf("signal relay HTTP %d", res.StatusCode)
	}
	b, err := io.ReadAll(io.LimitReader(res.Body, 1<<20+1))
	if err != nil || len(b) > 1<<20 || json.Unmarshal(b, reply, json.RejectUnknownMembers(true)) != nil {
		return crypto.ErrWire
	}
	return nil
}

func (m *Mailbox) Post(parent context.Context, channel string, signed any) error {
	ctx, cancel := context.WithTimeout(parent, 6*time.Second)
	defer cancel()
	key, err := m.db.PairingKey(m.peer)
	if err != nil {
		return err
	}
	defer clear(key)
	plain, err := crypto.Canonical(signed)
	if err != nil {
		return err
	}
	box, err := SealBox(key, channel, plain)
	if err != nil {
		return err
	}
	body, err := json.Marshal(box)
	if err != nil {
		return err
	}
	var receipt signalrelay.Receipt
	if err = m.request(ctx, channel, "", body, &receipt); err != nil {
		return err
	}
	if receipt.Seq == 0 || receipt.Expires.IsZero() {
		return crypto.ErrWire
	}
	return nil
}

// Poll advances past undecryptable envelopes. The returned plaintext still
// requires direction, signature, lifetime and durable replay verification.
func (m *Mailbox) Poll(parent context.Context, channel string, after uint64, wait int) ([][]byte, uint64, error) {
	if wait < 0 || wait > 25 {
		return nil, after, crypto.ErrWire
	}
	ctx, cancel := context.WithTimeout(parent, time.Duration(wait+6)*time.Second)
	defer cancel()
	var batch signalrelay.Batch
	query := fmt.Sprintf("?after=%d&wait=%d", after, wait)
	if err := m.request(ctx, channel, query, nil, &batch); err != nil {
		return nil, after, err
	}
	if batch.Messages == nil {
		return nil, after, crypto.ErrWire
	}
	if len(batch.Messages) == 0 {
		return nil, after, nil
	}
	key, err := m.db.PairingKey(m.peer)
	if err != nil {
		return nil, after, err
	}
	defer clear(key)
	var out [][]byte
	for _, msg := range batch.Messages {
		if msg.Seq <= after {
			continue
		}
		after = msg.Seq
		if plain, err := OpenBox(key, channel, msg.Envelope); err == nil {
			out = append(out, plain)
		}
	}
	return out, after, nil
}
