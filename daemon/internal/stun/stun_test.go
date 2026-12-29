package stun

import (
	"context"
	"encoding/binary"
	"errors"
	"net"
	"net/netip"
	"testing"
	"time"
)

func response(req []byte, ap netip.AddrPort, xor bool) []byte {
	ip := ap.Addr().AsSlice()
	b := make([]byte, 28+len(ip))
	binary.BigEndian.PutUint16(b, 0x101)
	binary.BigEndian.PutUint16(b[2:], uint16(len(b)-20))
	copy(b[4:], req[4:20])
	b[21] = 1
	b[23] = byte(len(ip) + 4)
	b[25] = 1
	if len(ip) == 16 {
		b[25] = 2
	}
	binary.BigEndian.PutUint16(b[26:], ap.Port())
	copy(b[28:], ip)
	if xor {
		b[21] = 0x20
		b[26] ^= 0x21
		b[27] ^= 0x12
		for i := range ip {
			b[28+i] ^= req[4+i]
		}
	}
	return b
}

func mock(t *testing.T, mapping string, xor, badID bool) (string, <-chan netip.AddrPort) {
	t.Helper()
	conn, err := net.ListenUDP("udp4", &net.UDPAddr{IP: net.IPv4(127, 0, 0, 1)})
	if err != nil {
		t.Fatal(err)
	}
	done := make(chan struct{})
	seen := make(chan netip.AddrPort, 1)
	go func() {
		defer close(done)
		var req [21]byte
		n, from, err := conn.ReadFromUDPAddrPort(req[:])
		if err != nil {
			return
		}
		if n != 20 || binary.BigEndian.Uint32(req[:]) != 0x10000 || binary.BigEndian.Uint32(req[4:]) != cookie || !from.Addr().IsLoopback() {
			t.Error("bad binding request")
			return
		}
		seen <- from
		b := response(req[:], netip.MustParseAddrPort(mapping), xor)
		if badID {
			b[19] ^= 1
		}
		_, _ = conn.WriteToUDPAddrPort(b, from)
	}()
	t.Cleanup(func() { conn.Close(); <-done })
	return conn.LocalAddr().String(), seen
}

func TestMappedAddress(t *testing.T) {
	for _, mapping := range []string{"203.0.113.8:34567", "[2408:1234::abcd]:54321"} {
		for _, xor := range []bool{true, false} {
			server, _ := mock(t, mapping, xor, false)
			got := Probe(t.Context(), []string{"stun:" + server})
			want := Unknown
			if got.Mapped.Addr().Is6() {
				want = IPv6Direct
			}
			if got.Err != nil || got.Mapped.String() != mapping || got.NATType != want {
				t.Fatal(got)
			}
		}
	}
}

func TestMappingConsistency(t *testing.T) {
	for _, want := range []string{Cone, Symmetric} {
		mapping := "203.0.113.9:12345"
		a, first := mock(t, mapping, true, false)
		if want == Symmetric {
			mapping = "203.0.113.9:12346"
		}
		b, second := mock(t, mapping, false, false)
		got := Probe(t.Context(), []string{a, b})
		if got.NATType != want || got.Err != nil {
			t.Fatal(got)
		}
		if <-first != <-second {
			t.Fatal("probe changed local port")
		}
	}
}

func TestTransactionAndTimeout(t *testing.T) {
	server, _ := mock(t, "203.0.113.9:12345", true, true)
	ctx, cancel := context.WithTimeout(t.Context(), 150*time.Millisecond)
	defer cancel()
	r := Probe(ctx, []string{server})
	if r.NATType != Unknown || r.Mapped.IsValid() || r.Err == nil {
		t.Fatal(r)
	}
	ctx, cancel = context.WithCancel(t.Context())
	server, seen := mock(t, "203.0.113.9:12345", true, true)
	go func() {
		select {
		case <-seen:
			cancel()
		case <-ctx.Done():
		}
	}()
	defer cancel()
	start := time.Now()
	if r = Probe(ctx, []string{server}); !errors.Is(r.Err, context.Canceled) || time.Since(start) > time.Second {
		t.Fatal(r)
	}
	req := request()
	for _, i := range []int{0, 2, 4, 12, 22, 25} {
		b := response(req, netip.MustParseAddrPort("203.0.113.9:12345"), true)
		b[i] ^= 1
		if _, err := parse(b, req); err == nil {
			t.Fatal("accepted corrupt field", i)
		}
	}
}

func TestParallelLookup(t *testing.T) {
	server, _ := mock(t, "203.0.113.44:12345", true, false)
	_, port, _ := net.SplitHostPort(server)
	started := make(chan struct{})
	lookup := func(ctx context.Context, network, host string) ([]netip.Addr, error) {
		if host == "slow.example" {
			select {
			case <-started:
			case <-ctx.Done():
				t.Error("sequential DNS")
			}
			return nil, errServer
		}
		close(started)
		return []netip.Addr{netip.MustParseAddr("127.0.0.1")}, nil
	}
	got := probe(t.Context(), []string{"slow.example:3478", "fast.example:" + port}, lookup)
	if got.Mapped.String() != "203.0.113.44:12345" {
		t.Fatal(got)
	}
}
