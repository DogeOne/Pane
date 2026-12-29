package discovery

import (
	"context"
	"errors"
	"net"
	"net/netip"
	"slices"
	"sync"
	"syscall"
	"time"

	"golang.org/x/net/ipv4"
	"golang.org/x/net/ipv6"
	"golang.org/x/sys/windows"
	"pane/daemon/internal/netguard"
)

// Each socket owns one group membership and one outgoing interface for its
// entire lifetime, including responses and the final goodbye.
type link struct {
	index         int
	name, network string
}

func (l link) group() *net.UDPAddr {
	if l.network == "udp6" {
		return &net.UDPAddr{IP: net.ParseIP("ff02::fb"), Port: 5353, Zone: l.name}
	}
	return &net.UDPAddr{IP: net.ParseIP("224.0.0.251"), Port: 5353}
}

func reuseAddrControl(_, _ string, raw syscall.RawConn) error {
	var optErr error
	if err := raw.Control(func(fd uintptr) {
		optErr = windows.SetsockoptInt(windows.Handle(fd), windows.SOL_SOCKET, windows.SO_REUSEADDR, 1)
	}); err != nil {
		return err
	}
	return optErr
}

func listenMulticast(l link) (Transport, error) {
	cfg := net.ListenConfig{Control: reuseAddrControl}
	addr := "0.0.0.0:5353"
	if l.network == "udp6" {
		addr = "[::]:5353"
	}
	c, err := cfg.ListenPacket(context.Background(), l.network, addr)
	if err != nil {
		return nil, err
	}
	iface := &net.Interface{Index: l.index, Name: l.name}
	if l.network == "udp4" {
		pc := ipv4.NewPacketConn(c)
		if err = pc.JoinGroup(iface, l.group()); err == nil {
			err = pc.SetMulticastInterface(iface)
		}
		if err == nil {
			err = pc.SetMulticastTTL(255)
		}
	} else {
		pc := ipv6.NewPacketConn(c)
		if err = pc.JoinGroup(iface, l.group()); err == nil {
			err = pc.SetMulticastInterface(iface)
		}
		if err == nil {
			err = pc.SetMulticastHopLimit(255)
		}
	}
	if err != nil {
		c.Close()
		return nil, err
	}
	return c, nil
}

type snapshot map[link][]netip.Addr

func bindings(interfaces []net.Interface, adapters []netguard.LANAdapter, pair, mtls netip.Addr) snapshot {
	eligible := make(map[int]string)
	for _, iface := range interfaces {
		if iface.Flags&(net.FlagUp|net.FlagMulticast|net.FlagLoopback) == net.FlagUp|net.FlagMulticast {
			eligible[iface.Index] = iface.Name
		}
	}
	out := make(snapshot)
	for i := range adapters {
		a := &adapters[i]
		index := int(a.Row.InterfaceIndex)
		name, ok := eligible[index]
		if !ok || name != windows.UTF16ToString(a.Row.Alias[:]) {
			continue
		}
		var ips []netip.Addr
		for _, ip := range a.MulticastAddresses() {
			if (!pair.IsUnspecified() && pair.Unmap() != ip) || (!mtls.IsUnspecified() && mtls.Unmap() != ip) ||
				ip.Is6() && (pair.Is4() || mtls.Is4()) {
				continue
			}
			ips = append(ips, ip)
		}
		slices.SortFunc(ips, netip.Addr.Compare)
		ips = slices.Compact(ips)
		ips = ips[:min(len(ips), 8)]
		for _, ip := range ips {
			network := "udp4"
			if ip.Is6() {
				network = "udp6"
			}
			out[link{index, name, network}] = ips
		}
	}
	return out
}

// Start subscribes before enumerating so that a DHCP change during startup
// cannot be missed. Keep waiting even if sign-in precedes Wi-Fi association.
func Start(info ServiceInfo, pair, mtls netip.Addr) (*Advertiser, error) {
	if _, err := info.records(nil, 120); err != nil {
		return nil, err
	}
	scan := func() snapshot {
		interfaces, _ := net.Interfaces()
		return bindings(interfaces, netguard.LANAdapters(), pair, mtls)
	}
	return monitor(info, scan, listenMulticast, netguard.WatchWindows), nil
}

func monitor(info ServiceInfo, scan func() snapshot, listen func(link) (Transport, error), watch func(func()) (func(), error)) *Advertiser {
	changed := make(chan struct{}, 1)
	unsubscribe, err := watch(func() {
		select {
		case changed <- struct{}{}:
		default:
		}
	})
	if err != nil {
		unsubscribe = func() {} // The periodic scan also covers missed notifications.
	}
	a := &Advertiser{resume: make(chan struct{}, 1)}
	type binding struct {
		ips []netip.Addr
		ad  *Advertiser
	}
	active := make(map[link]binding)
	refresh := func(force bool) {
		want := scan()
		// Retire all stale records before any new cache-flush announcement.
		for l, b := range active {
			if force || !b.ad.Active() || !slices.Equal(b.ips, want[l]) {
				b.ad.Close()
				delete(active, l)
			}
		}
		for l, ips := range want {
			if _, exists := active[l]; exists {
				continue
			}
			t, err := listen(l)
			if err != nil {
				continue
			}
			if ad, err := StartOn(t, l.group(), ips, info); err == nil {
				active[l] = binding{ips, ad}
			}
		}
		a.active.Store(len(active) > 0)
	}
	refresh(false)
	quit, done := make(chan struct{}), make(chan struct{})
	go func() {
		defer close(done)
		ticker := time.NewTicker(time.Second)
		defer ticker.Stop()
		last := time.Now()
		scanAt := last.Add(15 * time.Second)
		for {
			force := false
			select {
			case <-quit:
				return
			case <-ticker.C:
				now := time.Now()
				force = ResumeGap(last, now)
				last = now
				if !force && now.Before(scanAt) {
					continue
				}
			case <-a.resume:
				force = true
			case <-changed:
				force = ResumeGap(last, time.Now())
			}
			last = time.Now()
			scanAt = last.Add(15 * time.Second)
			refresh(force)
		}
	}()
	a.stop = sync.OnceValue(func() error {
		unsubscribe()
		close(quit)
		<-done
		var err error
		for _, b := range active {
			err = errors.Join(err, b.ad.Close())
		}
		return err
	})
	return a
}
