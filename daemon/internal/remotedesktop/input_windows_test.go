package remotedesktop

import (
	"math"
	"slices"
	"strings"
	"testing"
	"unicode/utf16"

	"pane/daemon/internal/crypto"
)

func TestVirtualCoordinates(t *testing.T) {
	main := Monitor{Width: 1920, Height: 1080}
	left := Monitor{X: -1920, Width: 1920, Height: 1080}
	top := Monitor{X: 0, Y: -1080, Width: 1920, Height: 1080}
	for _, tc := range []struct {
		display Monitor
		all     []Monitor
		x, y    float64
		dx, dy  int32
	}{
		{main, []Monitor{main}, 0, 0, 0, 0},
		{main, []Monitor{main}, 0.5, 0.5, 32768, 32768},
		{main, []Monitor{main}, 1, 1, 65535, 65535},
		{left, []Monitor{main, left}, 0, 1, 0, 65535},
		{left, []Monitor{left, main}, 1, 0, 32759, 0},
		{main, []Monitor{main, left, top}, 0, 0, 32776, 32783},
		{top, []Monitor{top, left, main}, 1, 0, 65535, 0},
	} {
		ops, ok := pressed{}.plan([]Event{{Kind: "mouse_move", X: &tc.x, Y: &tc.y}}, tc.display, virtualBounds(tc.all))
		if !ok || len(ops) != 1 || ops[0] != (Input{Flags: move | absolute | virtualDesk, DX: tc.dx, DY: tc.dy}) {
			t.Fatal(tc, ops)
		}
	}
}

func TestInputPlan(t *testing.T) {
	events := []Event{
		{Kind: "mouse_move_rel", DX: new(-2000), DY: new(2000)},
		{Kind: "mouse_wheel", DX: new(2400), DY: new(-2400)},
		{Kind: "mouse_button", Button: "right", Action: "dblclick", X: new(0.0), Y: new(0.0)},
		{Kind: "mouse_button", Button: "middle", Action: "click"},
		{Kind: "mouse_button", Button: "left", Action: "down"},
		{Kind: "mouse_button", Button: "left", Action: "up"},
		{Kind: "key", VK: 0x11, Action: "down"},
		{Kind: "key", VK: 0x43, Action: "tap", Modifiers: []string{"ctrl", "shift"}},
		{Kind: "key", VK: 0x11, Action: "up"},
		{Kind: "key", VK: 0x09, Action: "tap", Modifiers: []string{"win", "alt"}},
	}
	ops, ok := pressed{}.plan(events, Monitor{}, Monitor{})
	want := []Input{
		{Flags: move, DX: -2000, DY: 2000}, {Flags: wheel, Data: -2400}, {Flags: hWheel, Data: 2400},
		{Flags: move | absolute | virtualDesk}, {Flags: rightDown}, {Flags: rightDown << 1}, {Flags: rightDown}, {Flags: rightDown << 1},
		{Flags: middleDown}, {Flags: middleDown << 1}, {Flags: leftDown}, {Flags: leftDown << 1},
		key(17, false), key(16, false), key(67, false), key(67, true), key(16, true), key(17, true),
		key(91, false), key(18, false), key(9, false), key(9, true), key(18, true), key(91, true),
	}
	if !ok || !slices.Equal(ops, want) {
		t.Fatal(ops)
	}
	for _, text := range []string{"a.中文!😀", strings.Repeat("😀", 256)} {
		ops, ok = pressed{}.plan([]Event{{Kind: "text", Text: text}}, Monitor{}, Monitor{})
		units := utf16.Encode([]rune(text))
		if !ok || len(ops) != len(units)*2 {
			t.Fatal(ops)
		}
		for i, u := range units {
			if ops[2*i] != (Input{Keyboard: true, Flags: keyUnicode, Scan: u}) || ops[2*i+1] != (Input{Keyboard: true, Flags: keyUnicode | keyUp, Scan: u}) {
				t.Fatal(ops)
			}
		}
	}
}

func TestInputAllowlist(t *testing.T) {
	del := Event{Kind: "key", Action: "tap", VK: 46}
	valid := Event{Kind: "key", Action: "tap", VK: 1}
	for _, bad := range []Event{
		{}, {Kind: "unknown"}, {Kind: "mouse_move"}, {Kind: "mouse_move", X: new(-0.1), Y: new(0.0)},
		{Kind: "mouse_move", X: new(math.NaN()), Y: new(0.5)}, {Kind: "mouse_move", X: new(1.0), Y: new(1.01)},
		{Kind: "mouse_button", Action: "click", Button: "left", X: new(0.0)},
		{Kind: "mouse_button", Action: "hold", Button: "left"}, {Kind: "mouse_button", Action: "click", Button: "back"},
		{Kind: "mouse_move_rel", DX: new(2001), DY: new(0)}, {Kind: "mouse_move_rel", DX: new(-2001), DY: new(0)},
		{Kind: "mouse_wheel", DX: new(0), DY: new(2401)}, {Kind: "mouse_wheel", DX: new(0), DY: new(-2401)}, {Kind: "mouse_wheel"},
		{Kind: "text"}, {Kind: "text", Text: "a\x00"}, {Kind: "text", Text: "\xff"}, {Kind: "text", Text: strings.Repeat("😀", 256) + "x"},
		{Kind: "key", VK: 255, Action: "tap"}, {Kind: "key", VK: 0, Action: "down"}, {Kind: "key", VK: 7, Action: "press"},
		{Kind: "key", VK: 46, Action: "tap", Modifiers: []string{"ctrl", "alt"}},
		{Kind: "key", VK: 1, Action: "tap", Modifiers: []string{"meta"}},
		{Kind: "key", VK: 1, Action: "tap", Modifiers: []string{"win", "win"}},
		{Kind: "key", VK: 1, Action: "tap", Modifiers: []string{"shift", "ctrl", "alt", "win", "ctrl"}},
		{Kind: "key", VK: 1, Action: "tap", Text: "extra"}, {Kind: "text", Text: "x", Action: "up"},
		{Kind: "text", Text: "x", Button: "right"}, {Kind: "text", Text: "x", DX: new(1)}, {Kind: "text", Text: "x", VK: 32},
	} {
		if ops, ok := (pressed{}).plan([]Event{valid, bad}, Monitor{}, Monitor{}); ok || len(ops) != 0 {
			t.Fatalf("accepted %+v", bad)
		}
	}
	var held pressed
	held.track(key(0xa3, false))
	if _, ok := held.plan([]Event{{Kind: "key", VK: 0xa4, Action: "down"}, del}, Monitor{}, Monitor{}); ok {
		t.Fatal("accepted split CAD")
	}
	for _, count := range []int{0, 1, 64, 65} {
		events := slices.Repeat([]Event{valid}, count)
		if _, ok := held.plan(events, Monitor{}, Monitor{}); ok != (count > 0 && count <= 64) {
			t.Fatal(count)
		}
	}
	for _, s := range []string{`{"kind":"key","vk":1,"extra":true}`, `{"kind":"mouse_move","x":null,"y":1}`, `{"kind":"key","kind":"text"}`, `{"kind":"mouse_move_rel","dx":0.1,"dy":0}`} {
		if _, err := crypto.DecodeWire[Event]([]byte(s)); err == nil {
			t.Fatal(s)
		}
	}
}

type recordingInput struct {
	events     []Input
	rejectOnce bool
}

func (r *recordingInput) Send(ops []Input) int {
	if r.rejectOnce {
		r.rejectOnce = false
		return 0
	}
	n := min(len(ops), 1) // exercise retries on partial SendInput
	r.events = append(r.events, ops[:n]...)
	return n
}

func TestStuckInputRelease(t *testing.T) {
	var p pressed
	r := &recordingInput{rejectOnce: true}
	for _, op := range []Input{key(0x11, false), key(0xa5, false), key(0x58, false), key(0x58, true),
		{Flags: leftDown}, {Flags: rightDown}, {Flags: middleDown}, {Flags: middleDown << 1}, {Keyboard: true, Scan: 0x4e2d, Flags: keyUnicode}} {
		p.track(op)
	}
	p.release(r)
	p.release(r)
	if p.held(0x58) {
		t.Fatal("released key remains held")
	}
	if p != (pressed{}) || len(r.events) != 5 {
		t.Fatal(p, r.events)
	}
	for _, want := range []Input{key(0x11, true), key(0xa5, true), {Flags: leftDown << 1}, {Flags: rightDown << 1}, {Keyboard: true, Scan: 0x4e2d, Flags: keyUnicode | keyUp}} {
		if !slices.Contains(r.events, want) {
			t.Fatal(r.events)
		}
	}
}

func TestClipboardBounds(t *testing.T) {
	for _, text := range []string{"", "Unicode 中文 😀", strings.Repeat("中", 21845) + "a", strings.Repeat("a", 65536)} {
		if !validClipboard(text) {
			t.Fatal(len(text))
		}
	}
	for _, text := range []string{"invalid\xff", "a\x00b", strings.Repeat("中", 21846), strings.Repeat("a", 65537)} {
		if validClipboard(text) {
			t.Fatal(len(text))
		}
	}
}

func TestRequestValidation(t *testing.T) {
	monitors := []Monitor{{Index: 0, Width: 1920, Height: 1080}, {Index: 1, Width: 903, Height: 503}}
	for _, bad := range []Request{{-1, 960, 15, 500, "", 0, false}, {2, 960, 15, 500, "", 0, false}, {0, 800, 15, 500, "", 0, false}, {0, 1280, 29, 500, "", 0, false}, {0, 1920, 60, 499, "", 0, false}, {0, 1600, 60, 20001, "", 0, false}} {
		if _, err := bad.spec(monitors); err == nil {
			t.Fatal(bad)
		}
	}
	for _, w := range []int{960, 1280, 1600, 1920} {
		for _, fps := range []int{15, 30, 60} {
			s, err := (Request{0, w, fps, 20000, "", 0, false}).spec(monitors)
			if err != nil || s.Width != w || s.Height != w*9/16 || s.FPS != fps {
				t.Fatal(s, err)
			}
		}
	}
	s, err := (Request{1, 1920, 15, 500, "", 0, false}).spec(monitors)
	if err != nil || s.Width != 902 || s.Height != 502 {
		t.Fatal(s, err)
	}
}
