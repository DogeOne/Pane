// Package lifecycle owns per-user Windows power requests and desktop diagnostics.
package lifecycle

import (
	"errors"
	"runtime"
	"sync"

	"golang.org/x/sys/windows"
)

type Reason string

const (
	Transfer      Reason = "transfer"
	Playback      Reason = "playback"
	Transcode     Reason = "transcode"
	RemoteDesktop Reason = "remote-desktop"

	continuous      uint32 = 0x80000000
	systemRequired  uint32 = 0x00000001
	displayRequired uint32 = 0x00000002
)

var (
	ErrClosed         = errors.New("power guard closed")
	setExecutionState = windows.NewLazySystemDLL("kernel32.dll").NewProc("SetThreadExecutionState")
)

func execute(flags uint32) error {
	previous, _, _ := setExecutionState.Call(uintptr(flags))
	if previous == 0 {
		return errors.New("SetThreadExecutionState failed")
	}
	return nil
}

// PowerGuard serializes lease transitions. Only the worker touches Win32.
// Call Close even when no leases remain.
type PowerGuard struct {
	mu       sync.Mutex
	leases   int
	displays int
	closed   bool
	closeErr error
	requests chan uint32
	replies  chan error
	done     chan struct{}
}

func NewPowerGuard() *PowerGuard {
	return newPowerGuard(execute)
}

func newPowerGuard(set func(uint32) error) *PowerGuard {
	g := &PowerGuard{requests: make(chan uint32), replies: make(chan error), done: make(chan struct{})}
	go func() {
		runtime.LockOSThread()
		defer close(g.done)
		// Exit while pinned so even a failed reset cannot return a thread
		// with a live execution-state request to the Go thread pool.
		for flags := range g.requests {
			g.replies <- set(flags)
		}
	}()
	return g
}

type Lease struct {
	release func() error
}

func (g *PowerGuard) Active() int {
	g.mu.Lock()
	defer g.mu.Unlock()
	return g.leases
}

func (l *Lease) Release() error { return l.release() }

func (g *PowerGuard) Acquire(reason Reason) (*Lease, error) {
	switch reason {
	case Transfer, Playback, Transcode, RemoteDesktop:
	default:
		return nil, errors.New("invalid activity for power request")
	}
	g.mu.Lock()
	defer g.mu.Unlock()
	if g.closed {
		return nil, ErrClosed
	}
	display := reason == RemoteDesktop
	if g.leases == 0 || display && g.displays == 0 {
		flags := continuous | systemRequired
		if display {
			flags |= displayRequired
		}
		g.requests <- flags
		if err := <-g.replies; err != nil {
			return nil, err
		}
	}
	g.leases++
	if display {
		g.displays++
	}
	return &Lease{release: sync.OnceValue(func() error { return g.release(display) })}, nil
}

func (g *PowerGuard) release(display bool) error {
	g.mu.Lock()
	defer g.mu.Unlock()
	if g.closed {
		return g.closeErr
	}
	g.leases--
	if display {
		g.displays--
	}
	if g.leases == 0 {
		if err := g.reset(); err != nil {
			return g.stop(err)
		}
	} else if display && g.displays == 0 {
		g.requests <- continuous | systemRequired
		if err := <-g.replies; err != nil {
			return g.stop(err)
		}
	}
	return nil
}

func (g *PowerGuard) reset() error {
	g.requests <- continuous
	return <-g.replies
}

func (g *PowerGuard) stop(err error) error {
	g.closed, g.closeErr = true, err
	close(g.requests)
	<-g.done
	return err
}

func (g *PowerGuard) Close() error {
	g.mu.Lock()
	defer g.mu.Unlock()
	if g.closed {
		return g.closeErr
	}
	var err error
	if g.leases > 0 {
		err = g.reset()
		g.leases = 0
		g.displays = 0
	}
	return g.stop(err)
}
