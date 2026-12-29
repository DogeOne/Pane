package discovery

import (
	"context"
	"errors"
	"net"
	"net/netip"
	"os"
	"slices"
	"strings"
	"testing"
	"testing/synctest"
	"time"

	dns "golang.org/x/net/dns/dnsmessage"
	"golang.org/x/net/ipv4"
	"golang.org/x/net/ipv6"
	"golang.org/x/sys/windows"
	"pane/daemon/internal/netguard"
)

func TestWindowsReuseAddrLoopback(t *testing.T) {
	cfg := net.ListenConfig{Control: reuseAddrControl}
	first, err := cfg.ListenPacket(context.Background(), "udp4", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer first.Close()
	second, err := cfg.ListenPacket(context.Background(), "udp4", first.LocalAddr().String())
	if err != nil {
		t.Fatalf("SO_REUSEADDR failed to share loopback UDP port: %v", err)
	}
	defer second.Close()
	for _, pc := range []net.PacketConn{first, second} {
		raw, err := pc.(*net.UDPConn).SyscallConn()
		if err != nil {
			t.Fatal(err)
		}
		var val int
		var optErr error
		if err := raw.Control(func(fd uintptr) {
			val, optErr = windows.GetsockoptInt(windows.Handle(fd), windows.SOL_SOCKET, windows.SO_REUSEADDR)
		}); err != nil || optErr != nil || val == 0 {
			t.Fatalf("SO_REUSEADDR=%d err=%v optErr=%v", val, err, optErr)
		}
	}
}

func TestWindowsMulticastCoexistence(t *testing.T) {
	if os.Getenv("PANE_LIVE_SOCKET_TESTS") != "1" {
		t.Skip("set PANE_LIVE_SOCKET_TESTS=1 to bind live UDP 5353 multicast sockets")
	}
	ifaces, err := net.Interfaces()
	if err != nil {
		t.Fatal(err)
	}
	anyIP := netip.IPv6Unspecified()
	links := bindings(ifaces, netguard.LANAdapters(), anyIP, anyIP)
	if len(links) == 0 {
		t.Skip("no active hardware LAN")
	}
	for l := range links {
		t.Run(l.name+"/"+l.network, func(t *testing.T) {
			for range 2 {
				socket, err := listenMulticast(l)
				if err != nil {
					t.Fatal(err)
				}
				defer socket.Close()
				c := socket.(*net.UDPConn)
				addr := c.LocalAddr().(*net.UDPAddr)
				if addr.Port != 5353 || !addr.IP.IsUnspecified() || (addr.IP.To4() != nil) != (l.network == "udp4") {
					t.Fatalf("wrong local address %v", addr)
				}
				var iface *net.Interface
				var ttl int
				if l.network == "udp4" {
					pc := ipv4.NewPacketConn(c)
					iface, err = pc.MulticastInterface()
					ttl, _ = pc.MulticastTTL()
				} else {
					pc := ipv6.NewPacketConn(c)
					iface, err = pc.MulticastInterface()
					ttl, _ = pc.MulticastHopLimit()
				}
				if err != nil || iface == nil || iface.Index != l.index || ttl != 255 {
					t.Fatalf("outgoing interface %v, TTL %d, error %v", iface, ttl, err)
				}
			}
		})
	}
}

func TestHardwareLANBindings(t *testing.T) {
	var interfaces []net.Interface
	var adapters []netguard.LANAdapter
	add := func(name, description string, ips ...string) {
		index := len(interfaces) + 1
		interfaces = append(interfaces, net.Interface{Index: index, Name: name, Flags: net.FlagUp | net.FlagMulticast})
		a := netguard.LANAdapter{Row: windows.MibIfRow2{
			InterfaceIndex: uint32(index), Type: windows.IF_TYPE_ETHERNET_CSMACD,
			InterfaceAndOperStatusFlags: 1, OperStatus: windows.IfOperStatusUp,
		}}
		copy(a.Row.Alias[:], windows.StringToUTF16(name))
		copy(a.Row.Description[:], windows.StringToUTF16(description))
		for _, ip := range ips {
			a.Addresses = append(a.Addresses, netip.MustParseAddr(ip))
		}
		adapters = append(adapters, a)
	}
	add("Wi-Fi", "Wireless", "fd00::1", "192.168.8.103", "100.64.1.2", "fd7a:115c:a1e0::42", "2001:db8::1")
	adapters[0].Row.Type = windows.IF_TYPE_IEEE80211
	add("Ethernet", "LAN", "172.16.1.2")
	add("vEthernet (WSL)", "Hyper-V Virtual Ethernet Adapter", "172.25.144.1")
	add("Ethernet 2", "Hyper-V", "172.25.144.1")
	add("Tailscale", "Tunnel", "100.64.1.4", "fd7a:115c:a1e0::2", "fe80::3")
	add("Office VPN", "Ethernet", "10.7.1.1")
	add("Ethernet 3", "Clash", "10.7.1.2")
	add("Soft", "LAN", "10.7.1.3")
	adapters[len(adapters)-1].Row.InterfaceAndOperStatusFlags = 0
	for _, flags := range []net.Flags{net.FlagUp, net.FlagMulticast, net.FlagUp | net.FlagMulticast | net.FlagLoopback} {
		add("Excluded", "LAN", "10.7.1.4")
		interfaces[len(interfaces)-1].Flags = flags
	}
	anyIP := netip.IPv6Unspecified()
	got := bindings(interfaces, adapters, anyIP, anyIP)
	v4 := netip.MustParseAddr("192.168.8.103")
	wifi := []netip.Addr{v4, netip.MustParseAddr("fd00::1")}
	if len(got) != 3 || !slices.Equal(got[link{1, "Wi-Fi", "udp4"}], wifi) ||
		!slices.Equal(got[link{1, "Wi-Fi", "udp6"}], wifi) ||
		!slices.Equal(got[link{2, "Ethernet", "udp4"}], []netip.Addr{netip.MustParseAddr("172.16.1.2")}) {
		t.Fatalf("unsafe or cross-interface records %v", got)
	}
	got = bindings(interfaces, adapters, v4, netip.IPv4Unspecified())
	if len(got) != 1 || !slices.Equal(got[link{1, "Wi-Fi", "udp4"}], []netip.Addr{v4}) {
		t.Fatalf("published unbound service %v", got)
	}
}

func TestWindowsRefresh(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		info := ServiceInfo{"testPC", strings.Repeat("a", 64), 4231, 4232}
		wifi := link{1, "Wi-Fi", "udp4"}
		wired := link{2, "Ethernet", "udp6"}
		old := []netip.Addr{netip.MustParseAddr("192.168.8.106"), netip.MustParseAddr("fd00::106")}
		fresh := []netip.Addr{netip.MustParseAddr("192.168.8.103"), netip.MustParseAddr("fd00::103")}
		current := snapshot{}
		var notify func()
		stopped := false
		watch := func(changed func()) (func(), error) {
			notify = changed
			return func() { stopped = true }, nil
		}
		var sockets []fake
		listen := func(l link) (Transport, error) {
			f := fake{make(chan []byte, 1), make(chan []byte, 8)}
			sockets = append(sockets, f)
			return f, nil
		}
		a := monitor(info, func() snapshot { return current }, listen, watch)
		defer a.Close()
		if a.Active() {
			t.Fatal("active before association")
		}
		check := func(i int, ips []netip.Addr, ttl uint32) {
			t.Helper()
			synctest.Wait()
			if i >= len(sockets) || len(sockets[i].out) != 1 {
				t.Fatalf("missing or duplicate packet on socket %d", i)
			}
			var msg dns.Message
			if err := msg.Unpack(<-sockets[i].out); err != nil {
				t.Fatal(err)
			}
			if len(msg.Answers) != 5 || msg.Answers[3].Body.(*dns.AResource).A != ips[0].As4() || msg.Answers[4].Body.(*dns.AAAAResource).AAAA != ips[1].As16() {
				t.Fatal(msg)
			}
			for _, r := range msg.Answers {
				if r.Header.TTL != ttl {
					t.Fatal(r)
				}
			}
		}
		current[wifi] = old
		notify()
		check(0, old, 120)
		notify()
		synctest.Wait()
		if !a.Active() || len(sockets) != 1 || len(sockets[0].out) != 0 {
			t.Fatal("unchanged link restarted")
		}
		current[wifi] = fresh
		notify()
		check(0, old, 0)
		check(1, fresh, 120)
		query := dns.Message{Questions: []dns.Question{{Name: dns.MustNewName(Service), Type: dns.TypePTR, Class: dns.ClassINET}}}
		b, err := query.Pack()
		if err != nil {
			t.Fatal(err)
		}
		sockets[1].in <- b
		check(1, fresh, 120)
		current[wired] = old
		notify()
		check(2, old, 120)
		delete(current, wifi)
		notify()
		check(1, fresh, 0)
		if err := a.Close(); err != nil || !stopped || a.Active() {
			t.Fatalf("shutdown failed %v", err)
		}
		check(2, old, 0)
		notify() // A callback already in flight must not block or reopen anything.
		synctest.Wait()
		for _, f := range sockets {
			if _, open := <-f.in; open || len(f.out) != 0 {
				t.Fatal("socket still active")
			}
		}
	})
}

func TestWindowsRefreshFallback(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		info := ServiceInfo{"testPC", strings.Repeat("a", 64), 4231, 4232}
		ips := []netip.Addr{netip.MustParseAddr("192.168.8.106")}
		scan := func() snapshot { return snapshot{link{1, "Wi-Fi", "udp4"}: ips} }
		attempts := 0
		listen := func(link) (Transport, error) {
			attempts++
			if attempts == 1 {
				return nil, errors.New("not ready")
			}
			return fake{make(chan []byte), make(chan []byte, 4)}, nil
		}
		a := monitor(info, scan, listen, func(func()) (func(), error) { return nil, errors.New("subscription unavailable") })
		defer a.Close()
		if a.Active() {
			t.Fatal("failed bind reported active")
		}
		time.Sleep(15 * time.Second)
		synctest.Wait()
		if !a.Active() || attempts != 2 {
			t.Fatal("did not recover after failed bind")
		}
		a.Resume()
		synctest.Wait()
		if attempts != 3 || !a.Active() {
			t.Fatal("unchanged membership not replaced")
		}
		now := time.Now()
		if ResumeGap(now, now.Add(time.Second)) || !ResumeGap(now, now.Add(time.Minute)) {
			t.Fatal("resume detection")
		}
	})
}
