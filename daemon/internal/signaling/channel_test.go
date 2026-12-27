package signaling

import (
	"errors"
	"testing"
	"time"

	"connect/daemon/internal/crypto"
)

func TestChannelVectorSkewRotationAndRevocation(t *testing.T) {
	f := setup(t)
	now := time.Unix(60*30000000+59, 0)
	resolver, err := NewChannels(f.pc.db, 60)
	check(t, err)
	resolver.now = func() time.Time { return now }
	var active []string
	for offset := int64(-2); offset <= 2; offset++ {
		c, err := DeriveChannel(f.key, "pc", "phone", 60, 30000000+offset)
		check(t, err)
		if offset == 0 && c.ChannelID != "BugrdCZ0doAVslGhf73BvqktHQB9BLcVy1w49oj38yE" {
			t.Fatal("v1 channel vector changed")
		}
		match, err := resolver.Resolve(c.ChannelID)
		if offset == -2 || offset == 2 {
			if !errors.Is(err, ErrChannel) {
				t.Fatal("out-of-window bucket", offset, err)
			}
		} else {
			check(t, err)
			if match != c || match.GrantsAuthorization || match.AcceptedOffsets != [3]int{-1, 0, 1} ||
				match.DeviceID != "phone" || match.KeyScope != "per_device_pairing_key" || match.Kind != "channel" {
				t.Fatal("bad channel policy")
			}
			active = append(active, c.ChannelID)
		}
	}
	t.Log("t-2 rejected, t-1/t/t+1 accepted without authorization, t+2 rejected")
	now = now.Add(time.Second)
	if _, err = resolver.Resolve(active[0]); !errors.Is(err, ErrChannel) {
		t.Fatal("stale cache")
	}
	next, err := DeriveChannel(f.key, "pc", "phone", 60, 30000002)
	check(t, err)
	if _, err = resolver.Resolve(next.ChannelID); err != nil {
		t.Fatal(err)
	}
	for _, other := range []struct {
		host, phone string
		epoch       int64
		key         []byte
	}{
		{"other", "phone", 60, f.key}, {"pc", "other", 60, f.key}, {"pc", "phone", 30, f.key}, {"pc", "phone", 60, make([]byte, 32)},
	} {
		c, err := DeriveChannel(other.key, other.host, other.phone, other.epoch, 30000001)
		check(t, err)
		if c.ChannelID == active[2] {
			t.Fatal("channel derivation omitted a parameter")
		}
	}
	check(t, f.pc.db.RevokeDevice("phone"))
	for _, id := range []string{active[1], active[2], next.ChannelID} {
		if _, err = resolver.Resolve(id); !errors.Is(err, ErrChannel) {
			t.Fatal("revoked bucket accepted")
		}
	}
	if _, err = NewChannels(f.pc.db, 0); err == nil {
		t.Fatal("zero epoch")
	}
}

func TestDeviceAndChannelRateLimits(t *testing.T) {
	f := setup(t)
	resolver, err := NewChannels(f.pc.db, 60)
	check(t, err)
	resolver.now = func() time.Time { return f.now }
	resolve := func(offset int64) error {
		c, err := DeriveChannel(f.key, "pc", "phone", 60, f.now.Unix()/60+offset)
		check(t, err)
		_, err = resolver.Resolve(c.ChannelID)
		return err
	}
	for range 12 {
		check(t, resolve(0))
	}
	if !errors.Is(resolve(0), ErrLimited) {
		t.Fatal("no channel limit")
	}
	for range 12 {
		check(t, resolve(1))
	}
	if !errors.Is(resolve(-1), ErrLimited) {
		t.Fatal("no aggregate device limit")
	}
	peer, err := crypto.NewIdentity()
	check(t, err)
	key, err := crypto.Decode(crypto.Nonce())
	check(t, err)
	check(t, f.pc.db.Pair("other", peer.SPKI(), key, f.now))
	c, err := DeriveChannel(key, "pc", "other", 60, f.now.Unix()/60)
	check(t, err)
	if _, err = resolver.Resolve(c.ChannelID); err != nil {
		t.Fatal("cross-device throttling", err)
	}
	f.now = f.now.Add(10 * time.Second)
	check(t, resolve(0))
}
