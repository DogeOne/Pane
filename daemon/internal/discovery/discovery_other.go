//go:build !windows

package discovery

import (
	"errors"
	"net"
	"net/netip"
	"sync"

	"golang.org/x/net/ipv4"
	"golang.org/x/net/ipv6"
)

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
	a := &Advertiser{}
	a.active.Store(true)
	a.stop = sync.OnceValue(func() error {
		var err error
		for _, a := range active {
			err = errors.Join(err, a.Close())
		}
		return err
	})
	return a, nil
}
