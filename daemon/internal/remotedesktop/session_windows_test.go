package remotedesktop

import (
	"context"
	"errors"
	"slices"
	"testing"
	"testing/synctest"
	"time"

	"pane/daemon/internal/lifecycle"
	"pane/daemon/internal/store"
)

type idleScreen struct{}

func (idleScreen) Available() bool { return true }

func (idleScreen) Capture(ctx context.Context, _ CaptureSpec, emit func(string, Frame) error) error {
	if err := emit("libx264", Frame{Flags: FlagKeyframe, Payload: nal(5, 0x80)}); err != nil {
		return err
	}
	<-ctx.Done()
	return ctx.Err()
}

func TestHeldInputLease(t *testing.T) {
	for _, mode := range []string{"renew", "released", "legacy", "key", "cancelled"} {
		t.Run(mode, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				power := lifecycle.NewPowerGuard()
				defer power.Close()
				input := new(recordingInput)
				ctx, cancel := context.WithCancel(t.Context())
				defer cancel()
				m := &Manager{
					desktop: Desktop{Input: input, Screen: idleScreen{}, Operable: func() bool {
						// Cancel during the desktop check, after admission and planning.
						if mode == "cancelled" && power.Active() > 0 {
							cancel()
						}
						return true
					}, Monitors: func() []Monitor { return []Monitor{{Width: 1920, Height: 1080}} }},
					settings: store.RemoteControlSettings{Enabled: true, AllowInput: true}, power: power,
				}
				defer m.Close()
				req := Request{MaxWidth: 1280, FPS: 30, BitrateKbps: 4000, HoldLeaseMs: 1500}
				if mode == "legacy" {
					req.HoldLeaseMs = 0
				}
				info, err := m.Start(t.Context(), t.Context(), "phone", req)
				if err != nil || info.HoldLeaseMs != req.HoldLeaseMs {
					t.Fatal(info, err)
				}
				if _, err := m.Attach("phone", info.SessionID); err != nil {
					t.Fatal(err)
				}
				send := func(events []Event, keepalive bool) error {
					return m.Input(ctx, "phone", info.SessionID, events, keepalive)
				}
				down := Event{Kind: "mouse_button", Button: "left", Action: "down"}
				want := []Input{{Flags: leftDown}, {Flags: leftDown << 1}}
				if mode == "key" {
					down = Event{Kind: "key", VK: 65, Action: "down"}
					want = []Input{key(65, false), key(65, true)}
				}
				err = send([]Event{down}, false)
				if mode == "cancelled" {
					if !errors.Is(err, context.Canceled) || !errors.Is(send([]Event{down}, false), context.Canceled) || len(input.events) != 0 {
						t.Fatal(err, input.events)
					}
					return
				}
				if err != nil {
					t.Fatal(err)
				}
				switch mode {
				case "renew":
					for range 3 {
						time.Sleep(time.Second)
						if err := send([]Event{}, true); err != nil {
							t.Fatal(err)
						}
					}
					time.Sleep(1499 * time.Millisecond)
					if _, active := m.Status(); !active || !slices.Equal(input.events, want[:1]) {
						t.Fatal("premature release", input.events)
					}
					if send([]Event{}, false) == nil || send([]Event{{Kind: "unknown"}}, true) == nil {
						t.Fatal("invalid renewal accepted")
					}
					time.Sleep(time.Millisecond)
				case "released", "legacy":
					if mode == "released" {
						up := down
						up.Action = "up"
						if err := send([]Event{up}, false); err != nil {
							t.Fatal(err)
						}
					} else {
						want = want[:1]
					}
					time.Sleep(time.Minute)
					synctest.Wait()
					if _, active := m.Status(); !active || m.active.holdTimer != nil || !slices.Equal(input.events, want) {
						t.Fatal("unexpected lease or session stop", input.events)
					}
					return
				case "key":
					time.Sleep(1500 * time.Millisecond)
				}
				synctest.Wait()
				if _, active := m.Status(); active || power.Active() != 0 || !slices.Equal(input.events, want) {
					t.Fatal("expired input was not released", input.events)
				}
			})
		})
	}
}

func TestUnattachedSessionCleanup(t *testing.T) {
	for _, cause := range []string{"attach timeout", "link closure", "partial injection"} {
		t.Run(cause, func(t *testing.T) {
			power := lifecycle.NewPowerGuard()
			defer power.Close()
			input := new(recordingInput)
			m := &Manager{
				desktop: Desktop{Input: input, Screen: idleScreen{}, Operable: func() bool { return true },
					Monitors: func() []Monitor { return []Monitor{{Width: 1920, Height: 1080}} }},
				settings: store.RemoteControlSettings{Enabled: true, AllowInput: true}, power: power,
			}
			defer m.Close()
			link, disconnect := context.WithCancel(t.Context())
			defer disconnect()
			info, err := m.Start(t.Context(), link, "phone", Request{0, 1280, 30, 4000, "", 0, false})
			if err != nil {
				t.Fatal(err)
			}
			action := "down"
			if cause == "partial injection" {
				action = "tap"
			}
			err = m.Input(t.Context(), "phone", info.SessionID, []Event{{Kind: "key", VK: 65, Action: action}}, false)
			switch cause {
			case "attach timeout":
				m.mu.Lock()
				m.active.idle.Reset(time.Millisecond)
				m.mu.Unlock()
			case "link closure":
				disconnect()
			case "partial injection":
				if !errors.Is(err, ErrUnavailable) {
					t.Fatal(err)
				}
			}
			if cause != "partial injection" && err != nil {
				t.Fatal(err)
			}
			deadline := time.Now().Add(2 * time.Second)
			for {
				if _, active := m.Status(); !active {
					break
				}
				if time.Now().After(deadline) {
					t.Fatal("abandoned session")
				}
				time.Sleep(time.Millisecond)
			}
			if power.Active() != 0 || !slices.Equal(input.events, []Input{key(65, false), key(65, true)}) {
				t.Fatal(input.events)
			}
		})
	}
}

func TestStreamBounds(t *testing.T) {
	for _, tc := range [][5]int{{2160, 3840, 1920, 1080, 1920}, {2160, 3840, 1280, 720, 1280}, {1920, 1080, 1920, 1920, 1080}, {2560, 2560, 1280, 720, 720}, {65, 8192, 960, 64, 960}, {999, 501, 1920, 998, 500}} {
		spec, err := (Request{0, tc[2], 30, 4000, "", 0, false}).spec([]Monitor{{Width: tc[0], Height: tc[1]}})
		if err != nil || spec.Width != tc[3] || spec.Height != tc[4] {
			t.Fatal(tc, spec, err)
		}
	}
}

type delayedClipboard struct {
	opened, resume chan struct{}
	wrote          bool
}

func (d *delayedClipboard) Read() (string, error) {
	close(d.opened)
	<-d.resume
	return "private", nil
}
func (d *delayedClipboard) Write(_ string, check func() error) error {
	close(d.opened)
	<-d.resume
	if err := check(); err != nil {
		return err
	}
	d.wrote = true
	return nil
}
func TestClipboardDoesNotDelayStop(t *testing.T) {
	for _, text := range []*string{nil, new("write")} {
		power := lifecycle.NewPowerGuard()
		defer power.Close()
		input := new(recordingInput)
		d := &delayedClipboard{opened: make(chan struct{}), resume: make(chan struct{})}
		m := &Manager{desktop: Desktop{Screen: idleScreen{}, Input: input, Operable: func() bool { return true }, Monitors: func() []Monitor { return []Monitor{{Width: 1920, Height: 1080}} }, Clipboard: d}, power: power, settings: store.RemoteControlSettings{Enabled: true, AllowClipboard: true, AllowInput: true}}
		defer m.Close()
		info, err := m.Start(t.Context(), t.Context(), "phone", Request{0, 1280, 30, 4000, "", 0, false})
		if err != nil {
			t.Fatal(err)
		}
		if err = m.Input(t.Context(), "phone", info.SessionID, []Event{{Kind: "key", VK: 65, Action: "down"}}, false); err != nil {
			t.Fatal(err)
		}
		result := make(chan bool, 1)
		go func() {
			v, err := m.Clipboard(t.Context(), "phone", info.SessionID, text)
			result <- v == "" && err == ErrSession
		}()
		<-d.opened
		stopped := make(chan bool, 1)
		go func() { m.StopLocal("phone"); _, active := m.Status(); stopped <- !active && len(input.events) == 2 }()
		select {
		case ok := <-stopped:
			close(d.resume)
			if !ok {
				t.Fatal("held input or active session")
			}
		case <-time.After(time.Second):
			close(d.resume)
			t.Fatal("stop blocked behind clipboard")
		}
		m.clipboardIO.Lock()
		m.clipboardIO.Unlock()
		if !<-result || d.wrote {
			t.Fatal("stale clipboard access")
		}
	}
}

func TestClipboardRegrantDoesNotAuthorizePendingIO(t *testing.T) {
	for _, text := range []*string{nil, new("write")} {
		db, err := store.OpenRemoteControl(t.TempDir())
		if err != nil {
			t.Fatal(err)
		}
		defer db.Close()
		power := lifecycle.NewPowerGuard()
		defer power.Close()
		d := &delayedClipboard{opened: make(chan struct{}), resume: make(chan struct{})}
		m := &Manager{db: db, desktop: Desktop{Screen: idleScreen{}, Input: new(recordingInput), Operable: func() bool { return true }, Monitors: func() []Monitor { return []Monitor{{Width: 1920, Height: 1080}} }, Clipboard: d}, power: power, settings: store.RemoteControlSettings{Enabled: true, AllowClipboard: true}}
		defer m.Close()
		info, err := m.Start(t.Context(), t.Context(), "phone", Request{0, 1280, 30, 4000, "", 0, false})
		if err != nil {
			t.Fatal(err)
		}
		result := make(chan bool, 1)
		go func() {
			v, err := m.Clipboard(t.Context(), "phone", info.SessionID, text)
			result <- v == "" && err == ErrClipboard
		}()
		<-d.opened
		if _, err := m.Clipboard(t.Context(), "phone", info.SessionID, nil); err != errClipboard {
			t.Fatal("slot not bounded", err)
		}
		for _, allow := range []bool{false, true} {
			if err := m.Update(func(v *store.RemoteControlSettings) { v.AllowClipboard = allow }); err != nil {
				t.Fatal(err)
			}
		}
		close(d.resume)
		if !<-result || d.wrote {
			t.Fatal("stale access after regrant")
		}
	}
}

func TestDisplaySnapshotBinding(t *testing.T) {
	m := Monitor{Index: 0, Name: "A", Width: 1920, Height: 1080, Primary: true}
	second := Monitor{Index: 1, Name: "B", X: -800, Width: 800, Height: 600}
	snapshot := displaySnapshot([]Monitor{m, second})
	request := Request{0, 1280, 30, 4000, snapshot[0].DisplayID, 0, false}
	if request.DisplayID == "" {
		t.Fatal("no ID")
	}
	if _, err := request.spec(displaySnapshot([]Monitor{second, m})); err != nil {
		t.Fatal(err)
	}
	for _, change := range []func(*Monitor){
		func(m *Monitor) { m.Name = "B" }, func(m *Monitor) { m.Primary = false }, func(m *Monitor) { m.X++ },
		func(m *Monitor) { m.Y++ }, func(m *Monitor) { m.Width-- }, func(m *Monitor) { m.Height-- },
	} {
		other := m
		change(&other)
		if _, err := request.spec(displaySnapshot([]Monitor{other, second})); err != ErrMonitorChanged {
			t.Fatal(other, err)
		}
	}
	for _, changed := range [][]Monitor{{m}, {second}, nil} {
		if _, err := request.spec(displaySnapshot(changed)); err != ErrMonitorChanged {
			t.Fatal(changed, err)
		}
	}
	request.DisplayID = ""
	if _, err := request.spec(displaySnapshot([]Monitor{m})); err != nil {
		t.Fatal(err)
	}
}
