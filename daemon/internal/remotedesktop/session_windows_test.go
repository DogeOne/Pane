package remotedesktop

import (
	"context"
	"errors"
	"slices"
	"testing"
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
			info, err := m.Start(t.Context(), link, "phone", Request{0, 1280, 30, 4000})
			if err != nil {
				t.Fatal(err)
			}
			action := "down"
			if cause == "partial injection" {
				action = "tap"
			}
			err = m.Input("phone", info.SessionID, []Event{{Kind: "key", VK: 65, Action: action}})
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
