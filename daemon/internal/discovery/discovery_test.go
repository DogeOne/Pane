package discovery

import (
	"io"
	"net"
	"net/netip"
	"slices"
	"strings"
	"testing"
	"time"

	dns "golang.org/x/net/dns/dnsmessage"
)

type fake struct{ in, out chan []byte }

func (f fake) ReadFrom(b []byte) (int, net.Addr, error) {
	q, ok := <-f.in
	if !ok {
		return 0, nil, io.EOF
	}
	return copy(b, q), nil, nil
}
func (f fake) WriteTo(b []byte, _ net.Addr) (int, error) {
	f.out <- slices.Clone(b)
	return len(b), nil
}
func (f fake) Close() error { close(f.in); return nil }

func TestOfflineDiscovery(t *testing.T) {
	f := fake{make(chan []byte, 1), make(chan []byte, 8)}
	info := ServiceInfo{"testPC", strings.Repeat("a", 64), 4231, 4232}
	ips := []netip.Addr{netip.MustParseAddr("192.168.1.20"), netip.MustParseAddr("fd00::20")}
	a, err := StartOn(f, &net.UDPAddr{}, ips, info)
	if err != nil {
		t.Fatal(err)
	}
	defer a.Close()
	check := func(ttl uint32) {
		t.Helper()
		var m dns.Message
		select {
		case b := <-f.out:
			if err := m.Unpack(b); err != nil {
				t.Fatal(err)
			}
		case <-time.After(5 * time.Second):
			t.Fatal("response timeout")
		}
		if !m.Response || !m.Authoritative || len(m.Answers) != 5 {
			t.Fatal(m)
		}
		for _, r := range m.Answers {
			if r.Header.TTL != ttl {
				t.Fatal(r)
			}
		}
		r := m.Answers
		srv := r[1].Body.(*dns.SRVResource)
		if r[0].Header.Name.String() != Service || r[0].Body.(*dns.PTRResource).PTR != r[1].Header.Name || srv.Port != 4232 || srv.Target != r[3].Header.Name || srv.Target != r[4].Header.Name {
			t.Fatal(r)
		}
		if !slices.Equal(r[2].Body.(*dns.TXTResource).TXT, []string{"v=1", "id=testPC", "fp=aaaaaaaaaaaaaaaa", "pair=4231", "mtls=4232"}) {
			t.Fatal(r[2])
		}
		if r[3].Body.(*dns.AResource).A != ips[0].As4() || r[4].Body.(*dns.AAAAResource).AAAA != ips[1].As16() {
			t.Fatal(r)
		}
	}
	check(120)
	q := dns.Message{Questions: []dns.Question{{Name: dns.MustNewName(Service), Type: dns.TypePTR, Class: dns.ClassINET}}}

	b, err := q.Pack()
	if err != nil {
		t.Fatal(err)
	}
	f.in <- b
	check(120)
	if err := a.Close(); err != nil {
		t.Fatal(err)
	}
	check(0)
}
