// Package signaling authenticates untrusted rendezvous messages. Discovery
// channels identify possible peers only. They convey no business permissions.
package signaling

import (
	"crypto/hmac"
	"crypto/sha256"
	"errors"
	"fmt"
	"sync"
	"time"

	"connect/daemon/internal/crypto"
	"connect/daemon/internal/store"
)

var (
	ErrChannel = errors.New("unknown or inactive channel")
	ErrLimited = errors.New("signaling rate limited")
)

type Channel struct {
	Kind                string `json:"kind"`
	DeviceID            string `json:"deviceId"`
	KeyScope            string `json:"keyScope"`
	EpochSeconds        int64  `json:"epochSeconds"`
	EpochBucket         int64  `json:"epochBucket"`
	AcceptedOffsets     [3]int `json:"acceptedOffsets"`
	ChannelID           string `json:"channelId"`
	GrantsAuthorization bool   `json:"grantsAuthorization"`
}

// DeriveChannel always takes IDs in host, phone order on both platforms.
// IDs cannot contain NUL, so the decimal fields and IDs are unambiguous.
func DeriveChannel(key []byte, hostID, phoneID string, seconds, bucket int64) (Channel, error) {
	if len(key) != 32 || !crypto.ValidID(hostID) || !crypto.ValidID(phoneID) || hostID == phoneID ||
		seconds < 1 || seconds > crypto.MaxSafeInteger || bucket < 0 || bucket > crypto.MaxSafeInteger {
		return Channel{}, ErrChannel
	}
	h := hmac.New(sha256.New, key)
	fmt.Fprintf(h, "connect/v1/channel\x00%s\x00%s\x00%d\x00%d", hostID, phoneID, seconds, bucket)
	return Channel{
		Kind: "channel", DeviceID: phoneID, KeyScope: "per_device_pairing_key",
		EpochSeconds: seconds, EpochBucket: bucket, AcceptedOffsets: [3]int{-1, 0, 1},
		ChannelID: crypto.Encode(h.Sum(nil)), GrantsAuthorization: false,
	}, nil
}

type Channels struct {
	db                  *store.Store
	seconds             int64
	now                 func() time.Time
	mu                  sync.Mutex
	bucket              int64
	revision            uint64
	cache               map[string]Channel
	failures            map[string]error
	reset               time.Time
	byDevice, byChannel map[string]int
	misses              int
}

func NewChannels(db *store.Store, epochSeconds int64) (*Channels, error) {
	if epochSeconds < 1 || epochSeconds > crypto.MaxSafeInteger {
		return nil, ErrChannel
	}
	return &Channels{db: db, seconds: epochSeconds, now: time.Now, bucket: -1}, nil
}

func (r *Channels) derive(id string, bucket int64) ([]Channel, error) {
	key, err := r.db.PairingKey(id)
	if err != nil {
		return nil, err
	}
	defer clear(key)
	var channels []Channel
	for b := max(0, bucket-1); b <= bucket+1; b++ {
		c, err := DeriveChannel(key, r.db.LocalID(), id, r.seconds, b)
		if err != nil {
			return nil, err
		}
		channels = append(channels, c)
	}
	return channels, nil
}

func isolated(err error) bool {
	return errors.Is(err, crypto.ErrProtection) || errors.Is(err, crypto.ErrIdentity) || errors.Is(err, store.ErrInactive)
}

// At most three entries per enrolled peer. No attacker-supplied IDs, secrets
// or authorization decisions are retained. Publish only complete rebuilds.
func (r *Channels) rebuild(bucket int64, revision uint64) error {
	ids, err := r.db.ActiveIDs()
	if err != nil {
		return err
	}
	index := make(map[string]Channel)
	failures := make(map[string]error)
	for _, id := range ids {
		cs, err := r.derive(id, bucket)
		if isolated(err) {
			failures[id] = err
			continue
		}
		if err != nil {
			return err
		}
		for _, c := range cs {
			index[c.ChannelID] = c
		}
	}
	r.cache, r.failures = index, failures
	r.bucket, r.revision = bucket, revision
	return nil
}

// PeerError is a local diagnostic for the last discovery index.
func (r *Channels) PeerError(id string) error {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.failures[id]
}

func (r *Channels) miss() (Channel, error) {
	if r.misses >= 256 {
		return Channel{}, ErrLimited
	}
	r.misses++
	return Channel{}, ErrChannel
}

// Resolve classifies misses in memory. Charge a recognized channel and
// its device before the live authenticated lookup, independently of misses.
func (r *Channels) Resolve(channelID string) (Channel, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	now := r.now()
	if !now.Before(r.reset) {
		r.reset = now.Add(10 * time.Second)
		r.byDevice = make(map[string]int)
		r.byChannel = make(map[string]int)
		r.misses = 0
	}
	if now.Unix() < 0 || len(channelID) != 43 {
		return r.miss()
	}
	bucket, revision := now.Unix()/r.seconds, r.db.PeerRevision()
	if bucket != r.bucket || revision != r.revision {
		if err := r.rebuild(bucket, revision); err != nil {
			return Channel{}, err
		}
	}
	c, ok := r.cache[channelID]
	if !ok {
		return r.miss()
	}
	if r.byDevice[c.DeviceID] >= 24 || r.byChannel[channelID] >= 12 {
		return Channel{}, ErrLimited
	}
	r.byDevice[c.DeviceID]++
	r.byChannel[channelID]++
	if _, err := r.db.Peer(c.DeviceID); err != nil {
		if isolated(err) {
			r.failures[c.DeviceID] = err
			return Channel{}, ErrChannel
		}
		return Channel{}, err
	}
	return c, nil
}
