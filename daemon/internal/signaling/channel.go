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
	cache               map[string][]Channel
	reset               time.Time
	byDevice, byChannel map[string]int
	attempts            int
}

func NewChannels(db *store.Store, epochSeconds int64) (*Channels, error) {
	if epochSeconds < 1 || epochSeconds > crypto.MaxSafeInteger {
		return nil, ErrChannel
	}
	return &Channels{db: db, seconds: epochSeconds, now: time.Now, bucket: -1}, nil
}

func (r *Channels) derive(id string) ([]Channel, error) {
	key, err := r.db.PairingKey(id)
	if err != nil {
		return nil, err
	}
	defer clear(key)
	var channels []Channel
	for b := max(0, r.bucket-1); b <= r.bucket+1; b++ {
		c, err := DeriveChannel(key, r.db.LocalID(), id, r.seconds, b)
		if err != nil {
			return nil, err
		}
		channels = append(channels, c)
	}
	return channels, nil
}

// Resolve only consults cached IDs for devices still active in SQLite.
// Neither the pairing key nor an authorization decision is cached.
func (r *Channels) Resolve(channelID string) (Channel, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	now := r.now()
	if !now.Before(r.reset) {
		r.reset = now.Add(10 * time.Second)
		r.byDevice = make(map[string]int)
		r.byChannel = make(map[string]int)
		r.attempts = 0
	}
	if r.attempts >= 256 {
		return Channel{}, ErrLimited
	}
	r.attempts++
	if now.Unix() < 0 || len(channelID) != 43 {
		return Channel{}, ErrChannel
	}
	if bucket := now.Unix() / r.seconds; bucket != r.bucket {
		r.bucket = bucket
		r.cache = make(map[string][]Channel)
	}
	ids, err := r.db.ActiveIDs()
	if err != nil {
		return Channel{}, err
	}
	for _, id := range ids {
		cs, found := r.cache[id]
		if !found {
			cs, err = r.derive(id)
			if errors.Is(err, store.ErrInactive) {
				continue
			}
			if err != nil {
				return Channel{}, err
			}
			r.cache[id] = cs
		}
		for _, c := range cs {
			if !hmac.Equal([]byte(c.ChannelID), []byte(channelID)) {
				continue
			}
			if r.byDevice[id] >= 24 || r.byChannel[channelID] >= 12 {
				return Channel{}, ErrLimited
			}
			if _, err := r.db.Peer(id); err != nil {
				return Channel{}, err
			}
			r.byDevice[id]++
			r.byChannel[channelID]++
			return c, nil
		}
	}
	return Channel{}, ErrChannel
}
