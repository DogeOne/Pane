package lifecycle

import (
	"encoding/json/v2"
	"errors"
	"slices"
	"sync"
	"testing"

	"golang.org/x/sys/windows"
)

type call struct {
	tid, flags uint32
}

func trace(t *testing.T, set func(uint32) error) (*PowerGuard, *[]call) {
	t.Helper()
	var calls []call
	g := newPowerGuard(func(flags uint32) error {
		calls = append(calls, call{windows.GetCurrentThreadId(), flags})
		if set != nil {
			return set(flags)
		}
		return nil
	})
	t.Cleanup(func() { g.Close() })
	return g, &calls
}

func checkTransitions(t *testing.T, calls []call, rounds int) {
	t.Helper()
	if len(calls) != 2*rounds || calls[0].tid == 0 {
		t.Fatalf("calls = %#v", calls)
	}
	for i, c := range calls {
		want := []uint32{0x80000001, 0x80000000}[i%2]
		if c.flags != want || c.flags&2 != 0 || c.tid != calls[0].tid {
			t.Fatalf("call %d = %#v, first = %#v", i, c, calls[0])
		}
	}
}

func TestWindowsExecutionState(t *testing.T) {
	g, calls := trace(t, execute)
	l, err := g.Acquire(Playback)
	if err != nil {
		t.Fatal(err)
	}
	if err = l.Release(); err != nil {
		t.Fatal(err)
	}
	checkTransitions(t, *calls, 1)
	t.Logf("SetThreadExecutionState thread match=%t flags=%#x -> %#x", (*calls)[0].tid == (*calls)[1].tid, (*calls)[0].flags, (*calls)[1].flags)
}

func TestReferenceCountAndClose(t *testing.T) {
	g, calls := trace(t, nil)
	if _, err := g.Acquire("idle"); err == nil {
		t.Fatal("idle allowed")
	}
	a, err := g.Acquire(Transfer)
	if err != nil {
		t.Fatal(err)
	}
	b, err := g.Acquire(Transcode)
	if err != nil {
		t.Fatal(err)
	}
	if a.Release() != nil || a.Release() != nil || len(*calls) != 1 {
		t.Fatal("early release")
	}
	if b.Release() != nil {
		t.Fatal("release")
	}
	checkTransitions(t, *calls, 1)
	c, err := g.Acquire(Playback)
	if err != nil {
		t.Fatal(err)
	}
	if g.Close() != nil || g.Close() != nil || c.Release() != nil {
		t.Fatal("close")
	}
	if _, err := g.Acquire(Playback); !errors.Is(err, ErrClosed) {
		t.Fatal(err)
	}
	checkTransitions(t, *calls, 2)
}

func TestConcurrentLeases(t *testing.T) {
	g, calls := trace(t, nil)
	const rounds = 12
	for i := range rounds {
		var wg sync.WaitGroup
		leases := make([]*Lease, 64)
		for j := range leases {
			wg.Go(func() {
				l, err := g.Acquire(Transfer)
				if err != nil {
					t.Error(err)
					return
				}
				leases[j] = l
			})
		}
		wg.Wait()
		if t.Failed() {
			return
		}
		if len(*calls) != 2*i+1 {
			t.Fatal("wrong active count")
		}
		for _, l := range leases {
			for range 2 {
				wg.Go(func() {
					if err := l.Release(); err != nil {
						t.Error(err)
					}
				})
			}
		}
		if i == rounds-1 {
			wg.Go(func() {
				if err := g.Close(); err != nil {
					t.Error(err)
				}
			})
		}
		wg.Wait()
	}
	checkTransitions(t, *calls, rounds)
}

func TestExecutionFailures(t *testing.T) {
	denied := errors.New("injected")
	n := 0
	g, calls := trace(t, func(flags uint32) error {
		n++
		if n == 1 || flags == 0x80000000 {
			return denied
		}
		return nil
	})
	if l, err := g.Acquire(Playback); l != nil || err != denied {
		t.Fatal(l, err)
	}
	l, err := g.Acquire(Transfer)
	if err != nil {
		t.Fatal(err)
	}
	if l.Release() != denied || l.Release() != denied || g.Close() != denied {
		t.Fatal("lost reset failure")
	}
	if _, err = g.Acquire(Playback); err != ErrClosed || len(*calls) != 3 {
		t.Fatal(err, *calls)
	}
}

func TestDesktopProbe(t *testing.T) {
	for _, d := range []Diagnostic{
		diagnostic(0, "active", true, "ac"), diagnostic(1, "disconnected", true, "battery"),
		diagnostic(1, "active", false, "ac"), diagnostic(1, "unknown", true, "unknown"),
	} {
		if d.PCOnline != "daemon_running" || d.DesktopOperable {
			t.Fatal(d)
		}
	}
	if !diagnostic(1, "active", true, "battery").DesktopOperable {
		t.Fatal("interactive session")
	}
	d := Probe()
	raw, err := json.Marshal(d)
	if err != nil || !slices.Contains([]string{"active", "disconnected", "inactive", "unknown"}, d.Session) ||
		!slices.Contains([]string{"battery", "ac", "unknown"}, d.PowerSource) || d.Monitors < 0 {
		t.Fatal(d, err)
	}
	t.Log(string(raw))
}

func TestDisplayLease(t *testing.T) {
	g, calls := trace(t, nil)
	transfer, _ := g.Acquire(Transfer)
	a, _ := g.Acquire(RemoteDesktop)
	b, _ := g.Acquire(RemoteDesktop)
	for _, l := range []*Lease{a, b, transfer} {
		if err := l.Release(); err != nil {
			t.Fatal(err)
		}
	}
	var flags []uint32
	for _, c := range *calls {
		flags = append(flags, c.flags)
	}
	if !slices.Equal(flags, []uint32{0x80000001, 0x80000003, 0x80000001, 0x80000000}) {
		t.Fatal(flags)
	}
}
