package signaling

import (
	"bytes"
	"context"
	"encoding/hex"
	"encoding/json/v2"
	"fmt"
	"io"
	"net"
	"net/http"
	"strconv"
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

type HTTPError struct {
	Status     int
	RetryAfter time.Duration
}

func (e *HTTPError) Error() string { return fmt.Sprintf("signal relay HTTP %d", e.Status) }

func retryAfter(value string) time.Duration {
	if seconds, err := strconv.ParseUint(value, 10, 64); err == nil {
		return time.Duration(min(seconds, 30)) * time.Second
	}
	if date, err := http.ParseTime(value); err == nil {
		return min(max(time.Until(date), 0), 30*time.Second)
	}
	return 0
}

func (m *Mailbox) request(ctx context.Context, channel, query string, data []byte, reply any, boot *string) error {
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
	if *boot != "" {
		req.Header.Set(signalrelay.BootHeader, *boot)
	}
	res, err := m.http.Do(req)
	if err != nil {
		return err
	}
	defer res.Body.Close()
	if res.StatusCode != status {
		return &HTTPError{res.StatusCode, retryAfter(res.Header.Get("Retry-After"))}
	}
	*boot = res.Header.Get(signalrelay.BootHeader)
	if *boot != "" {
		if raw, err := hex.DecodeString(*boot); err != nil || len(raw) != 16 {
			return crypto.ErrWire
		}
	}
	b, err := io.ReadAll(io.LimitReader(res.Body, 1<<20+1))
	if err != nil || len(b) > 1<<20 || json.Unmarshal(b, reply, json.RejectUnknownMembers(true)) != nil {
		return crypto.ErrWire
	}
	return nil
}

type PostReply struct {
	signalrelay.Receipt
	BootID string
}

func (m *Mailbox) Post(parent context.Context, channel string, signed any) error {
	_, err := m.PostWithReceipt(parent, channel, signed)
	return err
}

func (m *Mailbox) PostWithReceipt(parent context.Context, channel string, signed any) (PostReply, error) {
	ctx, cancel := context.WithTimeout(parent, 6*time.Second)
	defer cancel()
	key, err := m.db.PairingKey(m.peer)
	if err != nil {
		return PostReply{}, err
	}
	defer clear(key)
	plain, err := crypto.Canonical(signed)
	if err != nil {
		return PostReply{}, err
	}
	box, err := SealBox(key, channel, plain)
	if err != nil {
		return PostReply{}, err
	}
	body, err := json.Marshal(box)
	if err != nil {
		return PostReply{}, err
	}
	var result PostReply
	if err = m.request(ctx, channel, "", body, &result.Receipt, &result.BootID); err != nil {
		return PostReply{}, err
	}
	if result.Seq == 0 || result.Expires.IsZero() {
		return PostReply{}, crypto.ErrWire
	}
	return result, nil
}

type PollReply struct {
	Messages [][]byte
	After    uint64
	BootID   string
}

// Poll advances past undecryptable envelopes. The returned plaintext still
// requires direction, signature, lifetime and durable replay verification.
func (m *Mailbox) Poll(parent context.Context, channel string, after uint64, wait int) ([][]byte, uint64, error) {
	reply, err := m.PollWithBoot(parent, channel, after, wait, "")
	return reply.Messages, reply.After, err
}

func (m *Mailbox) PollWithBoot(parent context.Context, channel string, after uint64, wait int, boot string) (PollReply, error) {
	result := PollReply{After: after, BootID: boot}
	if wait < 0 || wait > 25 {
		return result, crypto.ErrWire
	}
	ctx, cancel := context.WithTimeout(parent, time.Duration(wait+6)*time.Second)
	defer cancel()
	var batch signalrelay.Batch
	query := fmt.Sprintf("?after=%d&wait=%d", after, wait)
	if err := m.request(ctx, channel, query, nil, &batch, &result.BootID); err != nil {
		return result, err
	}
	if batch.Messages == nil {
		return result, crypto.ErrWire
	}
	if len(batch.Messages) == 0 {
		return result, nil
	}
	key, err := m.db.PairingKey(m.peer)
	if err != nil {
		return result, err
	}
	defer clear(key)
	for _, msg := range batch.Messages {
		if msg.Seq <= result.After {
			continue
		}
		result.After = msg.Seq
		if plain, err := OpenBox(key, channel, msg.Envelope); err == nil {
			result.Messages = append(result.Messages, plain)
		}
	}
	return result, nil
}
