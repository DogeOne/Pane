package netguard

import (
	"runtime"
	"sync"
	"unsafe"

	"golang.org/x/sys/windows"
)

var subscriptions sync.Map
var onChange = windows.NewCallback(func(key unsafe.Pointer, _ uintptr, _ uint32) uintptr {
	if changed, ok := subscriptions.Load(key); ok {
		changed.(func())()
	}
	return 0
})

// WatchWindows subscribes before the first Revalidate. Stop on disconnect.
// VPN policy notifications and Pion OnSelectedCandidatePairChange should
// call Changed directly as they can occur without a routing-table update.
func (g *Guard) WatchWindows() (stop func(), err error) {
	unsubscribe, err := WatchWindows(g.Changed)
	if err != nil {
		g.Changed()
		return nil, err
	}
	return sync.OnceFunc(func() {
		unsubscribe()
		g.Changed()
	}), nil
}

// WatchWindows runs changed on IP interface, route or unicast address
// changes. The callback must not block or unsubscribe itself.
func WatchWindows(changed func()) (stop func(), err error) {
	var pin runtime.Pinner
	key := unsafe.Pointer(new(byte))
	pin.Pin(key)
	subscriptions.Store(key, changed)
	var handles []windows.Handle
	stop = sync.OnceFunc(func() {
		for _, h := range handles {
			windows.CancelMibChangeNotify2(h)
		}
		subscriptions.Delete(key)
		pin.Unpin()
	})
	for _, subscribe := range []func(uint16, uintptr, unsafe.Pointer, bool, *windows.Handle) error{
		windows.NotifyIpInterfaceChange, windows.NotifyRouteChange2, windows.NotifyUnicastIpAddressChange,
	} {
		var h windows.Handle
		if err = subscribe(windows.AF_UNSPEC, onChange, key, false, &h); err != nil {
			stop()
			return nil, err
		}
		handles = append(handles, h)
	}
	return stop, nil
}
