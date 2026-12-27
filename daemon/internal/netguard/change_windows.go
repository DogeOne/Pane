package netguard

import (
	"runtime"
	"sync"
	"unsafe"

	"golang.org/x/sys/windows"
)

var subscriptions sync.Map
var onChange = windows.NewCallback(func(key unsafe.Pointer, _ uintptr, _ uint32) uintptr {
	if g, ok := subscriptions.Load(key); ok {
		g.(*Guard).Changed()
	}
	return 0
})

// WatchWindows subscribes before the first Revalidate. Stop on disconnect.
// VPN policy notifications and Pion OnSelectedCandidatePairChange should
// call Changed directly as they can occur without a routing-table update.
func (g *Guard) WatchWindows() (stop func(), err error) {
	var pin runtime.Pinner
	key := unsafe.Pointer(new(byte))
	pin.Pin(key)
	subscriptions.Store(key, g)
	var handles []windows.Handle
	stop = sync.OnceFunc(func() {
		for _, h := range handles {
			windows.CancelMibChangeNotify2(h)
		}
		subscriptions.Delete(key)
		pin.Unpin()
		g.Changed()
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
