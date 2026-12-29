// Package stun probes the configured RFC 5389 UDP endpoints. Mapping
// consistency is a diagnostic hint, never authorization or proof of TCP reachability.
package stun

import (
	"bytes"
	"context"
	"crypto/rand"
	"encoding/binary"
	"errors"
	"net"
	"net/netip"
	"regexp"
	"strconv"
	"strings"
	"time"
)

const (
	Unknown    = "unknown"
	IPv6Direct = "ipv6_direct"
	Cone       = "cone"
	Symmetric  = "symmetric"
	cookie     = 0x2112a442
	timeout    = 2500 * time.Millisecond
)

type Result struct {
	Mapped  netip.AddrPort
	NATType string
	Err     error
}

var (
	errInvalid = errors.New("invalid STUN response")
	errServer  = errors.New("expected STUN host:port")
	dns        = regexp.MustCompile(`^[A-Za-z0-9]([A-Za-z0-9-]{0,61}[A-Za-z0-9])?(\.[A-Za-z0-9]([A-Za-z0-9-]{0,61}[A-Za-z0-9])?)*$`)
)

// Address accepts only the UDP STUN subset shared with Pion.
func Address(server string) (string, error) {
	address := strings.TrimPrefix(server, "stun:")
	host, port, err := net.SplitHostPort(address)
	p, e := strconv.ParseUint(port, 10, 16)
	if err != nil || e != nil || p == 0 || net.JoinHostPort(host, port) != address {
		return "", errServer
	}
	if ip, err := netip.ParseAddr(host); err == nil {
		if ip.Zone() != "" || ip.Unmap().IsUnspecified() || ip.Unmap().IsMulticast() {
			return "", errServer
		}
	} else if len(host) > 253 || !dns.MatchString(host) || strings.Trim(host, "0123456789.") == "" || strings.EqualFold(host, "turn") || strings.EqualFold(host, "turns") {
		return "", errServer
	}
	return address, nil
}

func request() []byte {
	b := make([]byte, 20)
	binary.BigEndian.PutUint16(b, 1)
	binary.BigEndian.PutUint32(b[4:], cookie)
	rand.Read(b[8:])
	return b
}

func parse(packet, req []byte) (netip.AddrPort, error) {
	var mapped, xor netip.AddrPort
	if len(packet) < 20 || len(packet)%4 != 0 || binary.BigEndian.Uint16(packet) != 0x101 ||
		int(binary.BigEndian.Uint16(packet[2:])) != len(packet)-20 ||
		!bytes.Equal(packet[4:20], req[4:20]) {
		return mapped, errInvalid
	}
	for p := packet[20:]; len(p) > 0; {
		kind, n := binary.BigEndian.Uint16(p), int(binary.BigEndian.Uint16(p[2:]))
		padded := (n + 3) &^ 3
		if padded > len(p)-4 {
			return netip.AddrPort{}, errInvalid
		}
		attr := p[4 : 4+n]
		p = p[4+padded:]
		if kind != 1 && kind != 0x20 {
			continue
		}
		if !(n == 8 && attr[1] == 1 || n == 20 && attr[1] == 2) {
			return netip.AddrPort{}, errInvalid
		}
		port := binary.BigEndian.Uint16(attr[2:])
		addr := bytes.Clone(attr[4:])
		if kind == 0x20 {
			port ^= cookie >> 16
			for i := range addr {
				addr[i] ^= req[4+i]
			}
		}
		ip, _ := netip.AddrFromSlice(addr)
		if port == 0 || ip.IsUnspecified() || ip.IsMulticast() {
			return netip.AddrPort{}, errInvalid
		}
		ap := netip.AddrPortFrom(ip.Unmap(), port)
		if kind == 0x20 {
			xor = ap
		} else {
			mapped = ap
		}
	}
	if xor.IsValid() {
		return xor, nil
	}
	if !mapped.IsValid() {
		return mapped, errInvalid
	}
	return mapped, nil
}

// Use one local port per family across all destinations. Bind strictly to
// loopback for local targets and never mix local and external probes.
func probeGroup(ctx context.Context, targets []netip.AddrPort) Result {
	r := Result{NATType: Unknown}
	ip := targets[0].Addr()
	network := "udp4"
	if ip.Is6() {
		network = "udp6"
	}
	local := &net.UDPAddr{}
	if ip.IsLoopback() {
		local.IP = net.IP(ip.AsSlice())
	}
	conn, err := net.ListenUDP(network, local)
	if err != nil {
		r.Err = err
		return r
	}
	defer conn.Close()
	stop := context.AfterFunc(ctx, func() { _ = conn.Close() })
	defer stop()
	deadline, _ := ctx.Deadline()
	_ = conn.SetDeadline(deadline)
	pending := make(map[netip.AddrPort][]byte)
	for _, target := range targets {
		if _, exists := pending[target]; exists {
			continue
		}
		req := request()
		if _, err = conn.WriteToUDPAddrPort(req, target); err == nil {
			pending[target] = req
		} else {
			r.Err = err
		}
	}
	var buf [2048]byte
	for len(pending) > 0 {
		n, from, err := conn.ReadFromUDPAddrPort(buf[:])
		if err != nil {
			r.Err = err
			if ctx.Err() != nil {
				r.Err = ctx.Err()
			}
			break
		}
		req, ok := pending[from]
		if !ok {
			continue
		}
		ap, err := parse(buf[:n], req)
		if err != nil {
			continue
		}
		delete(pending, from)
		if ap.Addr().Is6() && ap.Addr().IsGlobalUnicast() && !ap.Addr().IsPrivate() {
			r.NATType = IPv6Direct
			if !r.Mapped.IsValid() {
				r.Mapped = ap
			}
			continue
		}
		if !r.Mapped.IsValid() {
			r.Mapped = ap
			continue
		}
		if r.NATType == IPv6Direct || r.NATType == Symmetric {
			continue
		}
		if ap.Port() != r.Mapped.Port() {
			r.NATType = Symmetric
		} else if ap == r.Mapped {
			r.NATType = Cone
		}
	}
	return r
}

func Probe(parent context.Context, stunAddrs []string) Result {
	return probe(parent, stunAddrs, net.DefaultResolver.LookupNetIP)
}

func probe(parent context.Context, stunAddrs []string, lookup func(context.Context, string, string) ([]netip.Addr, error)) Result {
	ctx, cancel := context.WithTimeout(parent, timeout)
	defer cancel()
	r := Result{NATType: Unknown}
	if len(stunAddrs) == 0 || len(stunAddrs) > 4 {
		r.Err = errServer
		return r
	}
	type group struct{ v6, loopback bool }
	groups := make(map[group][]netip.AddrPort)
	// Resolve concurrently, reserving the rest of the budget for UDP even
	// if one of the configured names never resolves.
	dnsCtx, stopDNS := context.WithTimeout(ctx, time.Second)
	defer stopDNS()
	type answer struct {
		ips  []netip.Addr
		port uint16
		err  error
	}
	answers := make(chan answer, len(stunAddrs))
	for _, server := range stunAddrs {
		address, err := Address(server)
		if err != nil {
			r.Err = err
			return r
		}
		host, port, _ := net.SplitHostPort(address)
		p, _ := strconv.ParseUint(port, 10, 16)
		go func() {
			ips, err := lookup(dnsCtx, "ip", host)
			answers <- answer{ips, uint16(p), err}
		}()
	}
resolve:
	for range stunAddrs {
		var a answer
		select {
		case a = <-answers:
		case <-dnsCtx.Done():
			r.Err = dnsCtx.Err()
			break resolve
		}
		if a.err != nil {
			r.Err = a.err
			continue
		}
		ips := a.ips
		// One observation per configured server, prefer IPv4 for NAT diagnosis.
		if len(ips) == 0 {
			continue
		}
		ip := ips[0].Unmap()
		for _, a := range ips {
			if a.Unmap().Is4() {
				ip = a.Unmap()
				break
			}
		}
		k := group{ip.Is6(), ip.IsLoopback()}
		groups[k] = append(groups[k], netip.AddrPortFrom(ip, a.port))
	}
	if ctx.Err() != nil {
		r.Err = ctx.Err()
		return r
	}
	results := make(chan Result, len(groups))
	for _, targets := range groups {
		go func() { results <- probeGroup(ctx, targets) }()
	}
	for range groups {
		v := <-results
		if v.Err != nil {
			r.Err = v.Err
		}
		if !r.Mapped.IsValid() || v.Mapped.Addr().Is4() {
			r.Mapped = v.Mapped
		}
		if v.NATType == IPv6Direct || r.NATType == Unknown || v.NATType == Symmetric && r.NATType != IPv6Direct {
			r.NATType = v.NATType
		}
	}
	return r
}
