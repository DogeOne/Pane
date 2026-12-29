package netguard

import (
	"errors"
	"net/netip"
	"sync"
	"testing"
	"unsafe"

	"golang.org/x/sys/windows"
)

func TestSharedWatcherFamilyAndLifecycle(t *testing.T) {
	starts, stops := 0, 0
	key := unsafe.Pointer(new(byte))
	w := SharedWatcher{start: func(cb func(change)) (func(), error) {
		starts++
		subscriptions.Store(key, cb)
		return func() { stops++; subscriptions.Delete(key) }, nil
	}}
	var calls [3]int
	var release []func()
	for i, family := range []uint16{windows.AF_INET, windows.AF_INET6, windows.AF_UNSPEC} {
		stop, err := w.Subscribe(family, func() { calls[i]++ })
		if err != nil {
			t.Fatal(err)
		}
		release = append(release, stop)
	}
	if starts != 1 || stops != 0 {
		t.Fatal(starts, stops)
	}
	check := func(want [3]int) {
		t.Helper()
		if calls != want {
			t.Fatalf("calls=%v want %v", calls, want)
		}
		calls = [3]int{}
	}
	var row windows.MibUnicastIpAddressRow
	row.Address.Family = windows.AF_INET6
	unicastChanged(key, &row, windows.MibDeleteInstance)
	row.Address.Family = windows.AF_INET
	check([3]int{0, 1, 1})
	unicastChanged(key, &row, windows.MibAddInstance)
	check([3]int{1, 0, 1})
	unicastChanged(key, nil, windows.MibParameterNotification)
	check([3]int{1, 1, 1})
	adapter := windows.MibIpInterfaceRow{Family: windows.AF_INET6, Connected: 1}
	interfaceChanged(key, &adapter, windows.MibParameterNotification)
	check([3]int{0, 1, 1})
	interfaceChanged(key, &adapter, windows.MibDeleteInstance)
	check([3]int{1, 1, 1})
	adapter.Connected = 0
	interfaceChanged(key, &adapter, windows.MibParameterNotification)
	check([3]int{1, 1, 1})
	var route windows.MibIpForwardRow2
	route.DestinationPrefix.Prefix.Family = windows.AF_INET6
	routeChanged(key, &route, windows.MibAddInstance)
	check([3]int{1, 1, 1})
	w.Changed(1234)
	check([3]int{1, 1, 1})
	release[1]()
	release[1]()
	w.Changed(windows.AF_UNSPEC)
	check([3]int{1, 0, 1})
	release[2]()
	if stops != 0 {
		t.Fatal("early teardown")
	}
	release[0]()
	if stops != 1 || len(w.subs) != 0 {
		t.Fatal("native registrations leaked")
	}
	w.Changed(windows.AF_UNSPEC)
	check([3]int{})
	stop, err := w.Subscribe(windows.AF_INET, func() {})
	if err != nil {
		t.Fatal(err)
	}
	stop()
	if starts != 2 || stops != 2 {
		t.Fatal("resubscribe", starts, stops)
	}
}

func TestSharedWatcherPermits(t *testing.T) {
	if AddressFamily(netip.MustParseAddr("::ffff:127.0.0.1")) != windows.AF_INET || AddressFamily(netip.MustParseAddr("2001:db8::1")) != windows.AF_INET6 || AddressFamily(netip.Addr{}) != windows.AF_UNSPEC {
		t.Fatal("incorrect address family")
	}
	w := SharedWatcher{start: func(func(change)) (func(), error) { return func() {}, nil }}
	g := New(fake{Observation{Evidence: full}})
	stop, err := g.Watch(&w, windows.AF_INET)
	if err != nil {
		t.Fatal(err)
	}
	defer stop()
	for _, event := range []change{{family: windows.AF_INET}, {family: windows.AF_UNSPEC}, {family: windows.AF_INET6, global: true}} {
		check(t, g, g.Revalidate(t.Context(), verified(sample())), "")
		permit, _ := g.Permit()
		w.Changed(windows.AF_INET6)
		if permit.Err() != nil {
			t.Fatal("IPv6 revoked IPv4")
		}
		w.dispatch(event)
		if permit.Err() == nil {
			t.Fatal("permit survived change")
		}
		check(t, g, g.Snapshot(), "network_changed")
	}
}

func TestSharedWatcherConcurrentNativeSubscriptions(t *testing.T) {
	var starts, stops int
	w := SharedWatcher{start: func(cb func(change)) (func(), error) {
		starts++
		stop, err := watchNative(cb)
		if err != nil {
			return nil, err
		}
		return func() { stop(); stops++ }, nil
	}}
	var wg sync.WaitGroup
	ready := make(chan func(), 32)
	for range cap(ready) {
		wg.Go(func() {
			stop, err := w.Subscribe(windows.AF_INET, func() {})
			if err != nil {
				t.Error(err)
				return
			}
			ready <- stop
		})
	}
	wg.Wait()
	close(ready)
	for stop := range ready {
		wg.Go(stop)
	}
	wg.Wait()
	if starts != 1 || stops != 1 {
		t.Fatal(starts, stops)
	}
}

func TestWatchFailurePauses(t *testing.T) {
	g := New(fake{Observation{Evidence: full}})
	g.Revalidate(t.Context(), verified(sample()))
	permit, _ := g.Permit()
	failed := errors.New("notification unavailable")
	w := SharedWatcher{start: func(func(change)) (func(), error) { return nil, failed }}
	if _, err := g.Watch(&w, windows.AF_INET); !errors.Is(err, failed) || permit.Err() == nil || len(w.subs) != 0 {
		t.Fatal(err)
	}
}
