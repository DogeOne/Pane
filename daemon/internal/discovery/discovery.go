// Package discovery publishes only unauthenticated hints. Trust and all
// authorization come from the separate QR and mTLS exchanges.
package discovery

import (
	"net"
	"net/netip"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	dns "golang.org/x/net/dns/dnsmessage"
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
	stop   func() error
	resume chan struct{}
	active atomic.Bool
}

// Active reports whether discovery currently has a working socket. A Windows
// advertiser can be waiting for a network at sign-in or after disconnect.
func (a *Advertiser) Active() bool { return a != nil && a.active.Load() }

// Resume asks the monitor to replace even unchanged group memberships.
func (a *Advertiser) Resume() {
	if a != nil {
		select {
		case a.resume <- struct{}{}:
		default:
		}
	}
}

// Wall time includes sleep even on systems whose monotonic clock pauses.
func ResumeGap(previous, now time.Time) bool {
	elapsed := now.Round(0).Sub(previous.Round(0))
	return elapsed >= 4*time.Second || elapsed < 0
}

func (a *Advertiser) Close() error {
	err := a.stop()
	a.active.Store(false)
	return err
}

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
	a := &Advertiser{}
	a.active.Store(true)
	var wg sync.WaitGroup
	wg.Go(func() {
		defer a.active.Store(false)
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
			if _, err := t.WriteTo(hello, group); err != nil {
				a.active.Store(false)
			}
			next = time.Now().Add(250 * time.Millisecond)
		}
	})
	// The goodbye is the final write. Close unblocks the reader.
	a.stop = sync.OnceValue(func() error {
		close(quit)
		<-sent
		err := t.Close()
		wg.Wait()
		return err
	})
	return a, nil
}
