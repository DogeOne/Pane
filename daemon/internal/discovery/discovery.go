// Package discovery publishes only unauthenticated hints. Trust and all
// authorization come from the separate QR and mTLS exchanges.
package discovery

import (
	"errors"
	"net"
	"net/netip"
	"strconv"
	"strings"
	"sync"
	"time"

	dns "golang.org/x/net/dns/dnsmessage"
	"golang.org/x/net/ipv4"
	"golang.org/x/net/ipv6"
	"pane/daemon/internal/crypto"
)

const Service = "_pane._tcp.local."

type ServiceInfo struct {
	HostID, Fingerprint string
	PairPort, MTLSPort  uint16
}

type Transport interface {
	ReadFrom([]byte) (int, net.Addr, error)
	WriteTo([]byte, net.Addr) (int, error)
	Close() error
}

type Advertiser struct {
	stop func() error
}

func (a *Advertiser) Close() error { return a.stop() }

func (s ServiceInfo) records(ips []netip.Addr, ttl uint32) (dns.Message, error) {
	if !crypto.ValidID(s.HostID) || !crypto.ValidDigest(s.Fingerprint) || s.PairPort == 0 || s.MTLSPort == 0 {
		return dns.Message{}, crypto.ErrWire
	}
	prefix := s.Fingerprint[:16]
	label := "pane-" + prefix
	instance := dns.MustNewName(label + "." + Service)
	host := dns.MustNewName(label + ".local.")
	msg := dns.Message{Header: dns.Header{Response: true, Authoritative: true}}
	add := func(name dns.Name, typ dns.Type, body dns.ResourceBody) {
		class := dns.ClassINET
		if typ != dns.TypePTR {
			class |= 0x8000
		}
		msg.Answers = append(msg.Answers, dns.Resource{Header: dns.ResourceHeader{Name: name, Type: typ, Class: class, TTL: ttl}, Body: body})
	}
	add(dns.MustNewName(Service), dns.TypePTR, &dns.PTRResource{PTR: instance})
	add(instance, dns.TypeSRV, &dns.SRVResource{Port: s.MTLSPort, Target: host})
	add(instance, dns.TypeTXT, &dns.TXTResource{TXT: []string{"v=1", "id=" + s.HostID, "fp=" + prefix, "pair=" + strconv.Itoa(int(s.PairPort)), "mtls=" + strconv.Itoa(int(s.MTLSPort))}})
	for _, ip := range ips {
		if ip.Is4() {
			add(host, dns.TypeA, &dns.AResource{A: ip.As4()})
		} else if ip.Is6() {
			add(host, dns.TypeAAAA, &dns.AAAAResource{AAAA: ip.As16()})
		}
	}
	return msg, nil
}

func matches(packet []byte, records []dns.Resource) bool {
	var p dns.Parser
	h, err := p.Start(packet)
	if err != nil || h.Response || h.OpCode != 0 || h.Truncated {
		return false
	}
	for range 32 {
		q, err := p.Question()
		if err != nil {
			return false
		}
		if class := q.Class & 0x7fff; class != dns.ClassINET && class != dns.ClassANY {
			continue
		}
		for _, r := range records {
			if (q.Type == r.Header.Type || q.Type == dns.TypeALL) && strings.EqualFold(q.Name.String(), r.Header.Name.String()) {
				return true
			}
		}
	}
	return false
}

// StartOn takes ownership of a single interface's packet socket.
func StartOn(t Transport, group net.Addr, ips []netip.Addr, info ServiceInfo) (*Advertiser, error) {
	msg, err := info.records(ips, 120)
	if err != nil {
		t.Close()
		return nil, err
	}
	hello, err := msg.Pack()
	if err != nil {
		t.Close()
		return nil, err
	}
	for i := range msg.Answers {
		msg.Answers[i].Header.TTL = 0
	}
	goodbye, err := msg.Pack()
	if err == nil {
		_, err = t.WriteTo(hello, group)
	}
	if err != nil {
		t.Close()
		return nil, err
	}
	quit := make(chan struct{})
	sent := make(chan struct{})
	queries := make(chan struct{}, 1)
	var wg sync.WaitGroup
	wg.Go(func() {
		b := make([]byte, 9000)
		for {
			n, _, err := t.ReadFrom(b)
			if err != nil {
				return
			}
			if matches(b[:n], msg.Answers) {
				select {
				case queries <- struct{}{}:
				default:
				}
			}
		}
	})
	wg.Go(func() {
		defer close(sent)
		refresh := time.NewTicker(time.Minute)
		defer refresh.Stop()
		var next time.Time
		for {
			select {
			case <-quit:
				_, _ = t.WriteTo(goodbye, group)
				return
			case <-refresh.C:
			case <-queries:
				if time.Now().Before(next) {
					continue
				}
			}
			_, _ = t.WriteTo(hello, group)
			next = time.Now().Add(250 * time.Millisecond)
		}
	})
	// The goodbye is the final write. Close unblocks the reader.
	return &Advertiser{stop: sync.OnceValue(func() error {
		close(quit)
		<-sent
		err := t.Close()
		wg.Wait()
		return err
	})}, nil
}

// Start binds a socket per address family on each eligible interface. Never
// publish an address from another NIC or an unbound service address.
func Start(info ServiceInfo, pair, mtls netip.Addr) (*Advertiser, error) {
	interfaces, err := net.Interfaces()
	if err != nil {
		return nil, err
	}
	var active []*Advertiser
	for _, iface := range interfaces {
		if iface.Flags&(net.FlagUp|net.FlagMulticast|net.FlagLoopback) != net.FlagUp|net.FlagMulticast {
			continue
		}
		addrs, _ := iface.Addrs()
		var ips []netip.Addr
		for _, addr := range addrs {
			prefix, err := netip.ParsePrefix(addr.String())
			ip := prefix.Addr().Unmap()
			if err != nil || !ip.IsPrivate() && !ip.IsLinkLocalUnicast() {
				continue
			}
			if (!pair.IsUnspecified() && pair.Unmap() != ip) || (!mtls.IsUnspecified() && mtls.Unmap() != ip) {
				continue
			}
			if ip.Is6() && (pair.Is4() || mtls.Is4()) {
				continue
			}
			ips = append(ips, ip)
			if len(ips) == 8 {
				break
			}
		}
		if len(ips) == 0 {
			continue
		}
		for _, network := range []string{"udp4", "udp6"} {
			group := &net.UDPAddr{IP: net.ParseIP("224.0.0.251"), Port: 5353}
			if network == "udp6" {
				group.IP = net.ParseIP("ff02::fb")
				group.Zone = iface.Name
			}
			c, err := net.ListenMulticastUDP(network, &iface, group)
			if err != nil {
				continue
			}
			if network == "udp4" {
				err = ipv4.NewPacketConn(c).SetMulticastTTL(255)
			} else {
				err = ipv6.NewPacketConn(c).SetMulticastHopLimit(255)
			}
			if err != nil {
				c.Close()
				continue
			}
			if a, err := StartOn(c, group, ips, info); err == nil {
				active = append(active, a)
			}
		}
	}
	if len(active) == 0 {
		return nil, errors.New("mDNS unavailable")
	}
	return &Advertiser{stop: sync.OnceValue(func() error {
		var err error
		for _, a := range active {
			err = errors.Join(err, a.Close())
		}
		return err
	})}, nil
}
