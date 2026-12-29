// Package signalrelay implements an ephemeral, opaque mailbox. It deliberately
// depends only on the standard library and has no access to pairing material.
package signalrelay

import (
	"crypto/rand"
	"encoding/base64"
	"encoding/hex"
	"encoding/json/v2"
	"io"
	"net"
	"net/http"
	"net/url"
	"regexp"
	"strconv"
	"sync"
	"time"
)

const MaxBody = 16384
const BootHeader = "Pane-Relay-Boot"

var channelPattern = regexp.MustCompile("^[A-Za-z0-9_-]{43}$")

func ValidChannel(id string) bool { return channelPattern.MatchString(id) }

type Box struct {
	Version    int    `json:"v"`
	Nonce      string `json:"nonce"`
	Ciphertext string `json:"ciphertext"`
}

func decodedSize(s string) int {
	b, err := base64.RawURLEncoding.Strict().DecodeString(s)
	if err != nil || base64.RawURLEncoding.EncodeToString(b) != s {
		return -1
	}
	return len(b)
}

func (b Box) Valid() bool {
	return b.Version == 1 && decodedSize(b.Nonce) == 12 && decodedSize(b.Ciphertext) >= 16
}

type Receipt struct {
	Seq     uint64    `json:"seq"`
	Expires time.Time `json:"expiresAtUtc"`
}
type Message struct {
	Receipt
	Received time.Time `json:"receivedAtUtc"`
	Envelope Box       `json:"envelope"`
}
type Batch struct {
	Messages []Message `json:"messages"`
}
type Config struct {
	MaxChannels, MaxPerChannel int
	TTL                        time.Duration
	MaxBodyBytes               int64
}
type mailbox struct {
	entries []Message
	changed chan struct{}
	touched time.Time
}
type bucket struct {
	tokens float64
	last   time.Time
}
type limits map[string]*bucket

// Retain depleted buckets independently of mailbox eviction. Bound even
// unsuccessful lookups and reject new keys while the table is saturated.
func (l limits) allow(key string, now time.Time, rate, burst float64) bool {
	b := l[key]
	if b == nil {
		if len(l) >= 32768 {
			// Sweep reclaims idle keys. Keep the saturated path O(1).
			return false
		}
		b = &bucket{burst, now}
		l[key] = b
	}
	b.tokens = min(burst, b.tokens+max(0, now.Sub(b.last).Seconds())*rate)
	b.last = now
	if b.tokens < 1 {
		return false
	}
	b.tokens--
	return true
}

type Relay struct {
	cfg           Config
	now           func() time.Time
	mu            sync.Mutex
	boxes         map[string]*mailbox
	ips, channels limits
	sequence      uint64
	bootID        string
}

func New(c Config) *Relay {
	if c.MaxChannels <= 0 {
		c.MaxChannels = 2048
	}
	if c.MaxPerChannel <= 0 {
		c.MaxPerChannel = 16
	}
	if c.TTL == 0 {
		c.TTL = time.Minute
	}
	c.TTL = max(10*time.Second, min(c.TTL, 120*time.Second))
	if c.MaxBodyBytes <= 0 || c.MaxBodyBytes > MaxBody {
		c.MaxBodyBytes = MaxBody
	}
	var seed [16]byte
	rand.Read(seed[:])
	return &Relay{bootID: hex.EncodeToString(seed[:]), cfg: c, now: time.Now, boxes: make(map[string]*mailbox), ips: limits{}, channels: limits{}}
}

func (m *mailbox) prune(now time.Time) {
	for len(m.entries) > 0 && !m.entries[0].Expires.After(now) {
		m.entries[0] = Message{}
		m.entries = m.entries[1:]
	}
}

// Sweep releases expired ciphertext even when the relay goes idle.
func (s *Relay) Sweep() {
	s.mu.Lock()
	defer s.mu.Unlock()
	now := s.now()
	for id, m := range s.boxes {
		m.prune(now)
		if len(m.entries) == 0 && now.Sub(m.touched) > 30*time.Second {
			close(m.changed)
			delete(s.boxes, id)
		}
	}
	for _, table := range []limits{s.ips, s.channels} {
		for k, b := range table {
			if now.Sub(b.last) >= time.Minute {
				delete(table, k)
			}
		}
	}
}

// Called under mu. Nonblocking GETs never allocate a new mailbox.
func (s *Relay) box(id string, now time.Time) *mailbox {
	if m := s.boxes[id]; m != nil {
		m.prune(now)
		return m
	}
	if len(s.boxes) >= s.cfg.MaxChannels {
		var oldest string
		for key, m := range s.boxes {
			m.prune(now)
			if len(m.entries) == 0 {
				oldest = key
				break
			}
			if oldest == "" || m.touched.Before(s.boxes[oldest].touched) {
				oldest = key
			}
		}
		close(s.boxes[oldest].changed)
		delete(s.boxes, oldest)
	}
	m := &mailbox{touched: now, changed: make(chan struct{})}
	s.boxes[id] = m
	return m
}

func (s *Relay) post(id string, b Box) Receipt {
	s.mu.Lock()
	defer s.mu.Unlock()
	now := s.now().UTC()
	m := s.box(id, now)
	s.sequence++
	receipt := Receipt{s.sequence, now.Add(s.cfg.TTL)}
	if len(m.entries) >= s.cfg.MaxPerChannel {
		m.entries[0] = Message{}
		m.entries = m.entries[1:]
	}
	m.entries = append(m.entries, Message{receipt, now, b})
	m.touched = now
	close(m.changed)
	m.changed = make(chan struct{})
	return receipt
}

func (s *Relay) read(id string, after uint64, subscribe bool) (Batch, <-chan struct{}) {
	s.mu.Lock()
	defer s.mu.Unlock()
	var batch Batch
	if !subscribe && s.boxes[id] == nil {
		return batch, nil
	}
	now := s.now()
	m := s.box(id, now)
	if subscribe && len(m.entries) == 0 {
		m.touched = now
	}
	for _, v := range m.entries {
		if v.Seq > after {
			batch.Messages = append(batch.Messages, v)
		}
	}
	if len(batch.Messages) > 0 {
		return batch, nil
	}
	return batch, m.changed
}

func number(q url.Values, name string) (uint64, bool) {
	if !q.Has(name) {
		return 0, true
	}
	n, err := strconv.ParseUint(q.Get(name), 10, 64)
	return n, err == nil && len(q[name]) == 1
}

func write(w http.ResponseWriter, status int, value any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_ = json.MarshalWrite(w, value)
}

var pathPattern = regexp.MustCompile("^/v1/signal/channels/([^/]+)/messages$")

func (s *Relay) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Cache-Control", "no-store")
	if r.URL.Path == "/healthz" && r.Method == "GET" {
		write(w, 200, map[string]bool{"ok": true})
		return
	}
	ip, _, err := net.SplitHostPort(r.RemoteAddr)
	if err != nil {
		ip = r.RemoteAddr
	}
	match := pathPattern.FindStringSubmatch(r.URL.Path)
	if match != nil {
		w.Header().Set(BootHeader, s.bootID)
	}
	s.mu.Lock()
	now := s.now()
	allowed := s.ips.allow(ip, now, 20, 100)
	if allowed && match != nil && ValidChannel(match[1]) {
		allowed = s.channels.allow(match[1], now, 8, 48)
	}
	s.mu.Unlock()
	if !allowed {
		w.Header().Set("Retry-After", "1")
		w.WriteHeader(429)
		return
	}
	if match == nil {
		w.WriteHeader(404)
		return
	}
	id := match[1]
	if !ValidChannel(id) || r.URL.RawPath != "" {
		w.WriteHeader(400)
		return
	}
	switch r.Method {
	case "POST":
		body, err := io.ReadAll(http.MaxBytesReader(w, r.Body, s.cfg.MaxBodyBytes))
		if err != nil {
			w.WriteHeader(413)
			return
		}
		var b Box
		if json.Unmarshal(body, &b, json.RejectUnknownMembers(true)) != nil || !b.Valid() {
			w.WriteHeader(400)
			return
		}
		write(w, 201, s.post(id, b))
	case "GET":
		q, err := url.ParseQuery(r.URL.RawQuery)
		after, a := number(q, "after")
		wait, b := number(q, "wait")
		if !a || !b || err != nil || wait > 25 {
			w.WriteHeader(400)
			return
		}
		for name := range q {
			if name != "after" && name != "wait" {
				w.WriteHeader(400)
				return
			}
		}
		// A cursor from a different relay cannot satisfy a long poll. Let the
		// caller see the new boot ID immediately and retry from zero.
		if boot := r.Header.Get(BootHeader); boot != "" && boot != s.bootID {
			wait = 0
		}
		batch, changed := s.read(id, after, wait != 0)
		if wait > 0 && changed != nil {
			timer := time.NewTimer(time.Duration(wait) * time.Second)
			defer timer.Stop()
			for changed != nil {
				select {
				case <-r.Context().Done():
					return
				case <-timer.C:
					batch, _ = s.read(id, after, false)
					write(w, 200, batch)
					return
				case <-changed:
					// An older sequence cannot satisfy this cursor. Keep
					// the original deadline and never recreate an evicted box.
					batch, changed = s.read(id, after, false)
				}
			}
		}
		write(w, 200, batch)
	default:
		w.Header().Set("Allow", "GET, POST")
		w.WriteHeader(405)
	}
}
