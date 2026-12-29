package netguard

import (
	"net/netip"
	"runtime"
	"sync"
	"unsafe"

	"golang.org/x/sys/windows"
)

// The zero value owns a single set of native registrations while in use.
// Serialize registration and teardown separately from dispatch. Windows may
// invoke callbacks during registration, and cancellation waits for them.
type SharedWatcher struct {
	lifecycle sync.Mutex
	stop      func()
	start     func(func(change)) (func(), error)

	mu   sync.RWMutex
	subs map[*subscription]struct{}
}

type subscription struct {
	family  uint16
	changed func()
}

type change struct {
	family uint16
	global bool // routes and interface loss invalidate the whole path proof
}

func AddressFamily(addr netip.Addr) uint16 {
	switch {
	case addr.Unmap().Is4():
		return windows.AF_INET
	case addr.Is6():
		return windows.AF_INET6
	default:
		return windows.AF_UNSPEC
	}
}

func normalizedFamily(family uint16) uint16 {
	if family == windows.AF_INET || family == windows.AF_INET6 {
		return family
	}
	return windows.AF_UNSPEC
}

// Subscribe before validation. Callbacks must only revoke permits or signal
// workers, never block on I/O or unsubscribe from inside a callback.
func (w *SharedWatcher) Subscribe(family uint16, changed func()) (func(), error) {
	w.lifecycle.Lock()
	defer w.lifecycle.Unlock()
	if w.stop == nil {
		start := w.start
		if start == nil {
			start = watchNative
		}
		stop, err := start(w.dispatch)
		if err != nil {
			return nil, err
		}
		w.stop = stop
	}
	sub := &subscription{normalizedFamily(family), changed}
	w.mu.Lock()
	if w.subs == nil {
		w.subs = make(map[*subscription]struct{})
	}
	w.subs[sub] = struct{}{}
	w.mu.Unlock()
	return sync.OnceFunc(func() {
		w.lifecycle.Lock()
		defer w.lifecycle.Unlock()
		w.mu.Lock()
		delete(w.subs, sub)
		last := len(w.subs) == 0
		w.mu.Unlock()
		if last {
			w.stop()
			w.stop = nil
		}
	}), nil
}

// Changed accepts additional family-specific notifications from the host.
// An unknown family (including AF_UNSPEC) always invalidates all permits.
func (w *SharedWatcher) Changed(family uint16) {
	w.dispatch(change{family: family})
}

func (w *SharedWatcher) dispatch(event change) {
	family := normalizedFamily(event.family)
	w.mu.RLock()
	defer w.mu.RUnlock()
	for sub := range w.subs {
		if event.global || family == windows.AF_UNSPEC || sub.family == windows.AF_UNSPEC || sub.family == family {
			sub.changed()
		}
	}
}

var defaultWatcher SharedWatcher

func (g *Guard) WatchWindows() (func(), error) {
	return g.Watch(&defaultWatcher, windows.AF_UNSPEC)
}

func (g *Guard) Watch(w *SharedWatcher, family uint16) (func(), error) {
	stop, err := w.Subscribe(family, g.Changed)
	if err != nil {
		g.Changed()
		return nil, err
	}
	return sync.OnceFunc(func() {
		stop()
		g.Changed()
	}), nil
}

// Keep existing consumers that cannot scope a path to one family fail-closed.
func WatchWindows(changed func()) (func(), error) {
	return defaultWatcher.Subscribe(windows.AF_UNSPEC, changed)
}

var subscriptions sync.Map

func dispatchNative(key unsafe.Pointer, event change) uintptr {
	if cb, ok := subscriptions.Load(key); ok {
		cb.(func(change))(event)
	}
	return 0
}

// Windows owns each row only for the duration of the callback. Copy the
// family and loss flags here, never queue the native pointer for later use.
func interfaceChanged(key unsafe.Pointer, row *windows.MibIpInterfaceRow, kind uint32) uintptr {
	var event change
	if row != nil {
		event.family = row.Family
		event.global = kind == windows.MibDeleteInstance || row.Connected == 0 || kind > windows.MibDeleteInstance
	}
	return dispatchNative(key, event)
}

func routeChanged(key unsafe.Pointer, row *windows.MibIpForwardRow2, _ uint32) uintptr {
	event := change{global: true}
	if row != nil {
		event.family = row.DestinationPrefix.Prefix.Family
	}
	return dispatchNative(key, event)
}

func unicastChanged(key unsafe.Pointer, row *windows.MibUnicastIpAddressRow, kind uint32) uintptr {
	var event change
	if row != nil {
		event.family = row.Address.Family
		event.global = kind > windows.MibDeleteInstance
	}
	return dispatchNative(key, event)
}

var notifications = [...]struct {
	register func(uint16, uintptr, unsafe.Pointer, bool, *windows.Handle) error
	callback uintptr
}{
	{windows.NotifyIpInterfaceChange, windows.NewCallback(interfaceChanged)},
	{windows.NotifyRouteChange2, windows.NewCallback(routeChanged)},
	{windows.NotifyUnicastIpAddressChange, windows.NewCallback(unicastChanged)},
}

func watchNative(changed func(change)) (func(), error) {
	var pin runtime.Pinner
	key := unsafe.Pointer(new(byte))
	pin.Pin(key)
	subscriptions.Store(key, changed)
	var handles []windows.Handle
	stop := sync.OnceFunc(func() {
		for _, h := range handles {
			windows.CancelMibChangeNotify2(h)
		}
		subscriptions.Delete(key)
		pin.Unpin()
	})
	for _, n := range notifications {
		var h windows.Handle
		if err := n.register(windows.AF_UNSPEC, n.callback, key, false, &h); err != nil {
			stop()
			return nil, err
		}
		handles = append(handles, h)
	}
	return stop, nil
}
