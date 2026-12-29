package remotedesktop

import (
	"math"
	"strings"
	"unicode/utf16"
	"unicode/utf8"
	"unsafe"
)

type Event struct {
	Kind      string   `json:"kind"`
	X         *float64 `json:"x,omitzero"`
	Y         *float64 `json:"y,omitzero"`
	DX        *int     `json:"dx,omitzero"`
	DY        *int     `json:"dy,omitzero"`
	Button    string   `json:"button,omitzero"`
	Action    string   `json:"action,omitzero"`
	VK        int      `json:"vk,omitzero"`
	Modifiers []string `json:"modifiers,omitzero"`
	Text      string   `json:"text,omitzero"`
}

const (
	move        = 0x0001
	leftDown    = 0x0002
	rightDown   = 0x0008
	middleDown  = 0x0020
	wheel       = 0x0800
	hWheel      = 0x1000
	virtualDesk = 0x4000
	absolute    = 0x8000
	keyExtended = 1
	keyUp       = 2
	keyUnicode  = 4
)

var buttons = map[string]uint32{"left": leftDown, "right": rightDown, "middle": middleDown}
var modifiers = map[string]uint16{"ctrl": 0x11, "shift": 0x10, "alt": 0x12, "win": 0x5b}

// Input is one normalized SendInput operation. Send returns the length of
// the successfully injected prefix, which can be shorter than the batch.
type Input struct {
	Keyboard     bool
	VK, Scan     uint16
	Flags        uint32
	DX, DY, Data int32
}

type InputInjector interface{ Send([]Input) int }
type WindowsInput struct{}

var sendInput = user32.NewProc("SendInput")

func (WindowsInput) Send(events []Input) int {
	if len(events) == 0 {
		return 0
	}
	// The INPUT union takes its size and alignment from MOUSEINPUT on both
	// Win32 and Win64. Unused time and dwExtraInfo fields stay zero.
	type mouseInput struct {
		X, Y, Data  int32
		Flags, Time uint32
		Extra       uintptr
	}
	type keyInput struct {
		VK, Scan uint16
		Flags    uint32
	}
	type native struct {
		Type uint32
		Data mouseInput
	}
	list := make([]native, len(events))
	for i, e := range events {
		if e.Keyboard {
			list[i].Type = 1
			*(*keyInput)(unsafe.Pointer(&list[i].Data)) = keyInput{e.VK, e.Scan, e.Flags}
		} else {
			list[i].Data = mouseInput{X: e.DX, Y: e.DY, Data: e.Data, Flags: e.Flags}
		}
	}
	n, _, _ := sendInput.Call(uintptr(len(list)), uintptr(unsafe.Pointer(&list[0])), unsafe.Sizeof(list[0]))
	return int(n)
}

func virtualBounds(monitors []Monitor) Monitor {
	b := monitors[0]
	for _, m := range monitors[1:] {
		right, bottom := max(b.X+b.Width, m.X+m.Width), max(b.Y+b.Height, m.Y+m.Height)
		b.X, b.Y = min(b.X, m.X), min(b.Y, m.Y)
		b.Width, b.Height = right-b.X, bottom-b.Y
	}
	return b
}

func normalizedAxis(v float64, origin, size, desktop, span int) int32 {
	pixel := float64(origin-desktop) + v*float64(size-1)
	return int32(math.Round(pixel * 65535 / float64(max(span-1, 1))))
}

func key(vk uint16, up bool) Input {
	e := Input{Keyboard: true, VK: vk}
	switch vk {
	case 0x21, 0x22, 0x23, 0x24, 0x25, 0x26, 0x27, 0x28, 0x2c, 0x2d, 0x2e, 0x5b, 0x5c, 0x5d, 0x6f, 0x90, 0xa3, 0xa5:
		e.Flags = keyExtended
	}
	if up {
		e.Flags |= keyUp
	}
	return e
}

type pressed struct {
	keys    [256]bool
	mouse   uint32
	unicode uint16
}

func (p *pressed) active() bool { return *p != (pressed{}) }

func (p *pressed) track(e Input) {
	switch {
	case !e.Keyboard:
		for _, flag := range buttons {
			if e.Flags == flag {
				p.mouse |= flag
			}
			if e.Flags == flag<<1 {
				p.mouse &^= flag
			}
		}
	case e.Flags&keyUnicode != 0:
		p.unicode = e.Scan
		if e.Flags&keyUp != 0 {
			p.unicode = 0
		}
	default:
		p.keys[e.VK] = e.Flags&keyUp == 0
	}
}

func (p *pressed) held(vk uint16) bool {
	if p.keys[vk] {
		return true
	}
	switch vk {
	case 0x10:
		return p.keys[0xa0] || p.keys[0xa1]
	case 0x11:
		return p.keys[0xa2] || p.keys[0xa3]
	case 0x12:
		return p.keys[0xa4] || p.keys[0xa5]
	case 0x5b:
		return p.keys[0x5c]
	}
	return false
}

func (p *pressed) release(in InputInjector) {
	var ups []Input
	for vk, down := range p.keys {
		if down {
			ups = append(ups, key(uint16(vk), true))
		}
	}
	for _, flag := range buttons {
		if p.mouse&flag != 0 {
			ups = append(ups, Input{Flags: flag << 1})
		}
	}
	if p.unicode != 0 {
		ups = append(ups, Input{Keyboard: true, Scan: p.unicode, Flags: keyUnicode | keyUp})
	}
	// A partially accepted release is progress. Bound retries only when
	// Windows is refusing all input (e.g. a switch to a secure desktop).
	for failures := 0; len(ups) > 0 && failures < 3; {
		n := in.Send(ups)
		if n == 0 {
			failures++
			continue
		}
		for _, e := range ups[:n] {
			p.track(e)
		}
		ups = ups[n:]
	}
}

// Validate and simulate the entire batch before injecting any of it. This
// catches forbidden chords formed across events, including handed modifiers.
func (p pressed) plan(events []Event, m, b Monitor) ([]Input, bool) {
	if len(events) < 1 || len(events) > 64 {
		return nil, false
	}
	var ops []Input
	for _, e := range events {
		if e.Kind != "key" && (e.VK != 0 || e.Modifiers != nil) ||
			e.Kind != "mouse_button" && e.Button != "" ||
			e.Kind != "key" && e.Kind != "mouse_button" && e.Action != "" ||
			e.Kind != "text" && e.Text != "" ||
			e.Kind != "mouse_move_rel" && e.Kind != "mouse_wheel" && (e.DX != nil || e.DY != nil) {
			return nil, false
		}
		if e.X != nil || e.Y != nil || e.Kind == "mouse_move" {
			if e.Kind != "mouse_move" && e.Kind != "mouse_button" || e.X == nil || e.Y == nil ||
				!(*e.X >= 0 && *e.X <= 1 && *e.Y >= 0 && *e.Y <= 1) {
				return nil, false
			}
			ops = append(ops, Input{Flags: move | absolute | virtualDesk,
				DX: normalizedAxis(*e.X, m.X, m.Width, b.X, b.Width), DY: normalizedAxis(*e.Y, m.Y, m.Height, b.Y, b.Height)})
		}
		switch e.Kind {
		case "mouse_move":
		case "mouse_move_rel", "mouse_wheel":
			limit := 2000
			if e.Kind == "mouse_wheel" {
				limit = 2400
			}
			if e.DX == nil || e.DY == nil || *e.DX < -limit || *e.DX > limit || *e.DY < -limit || *e.DY > limit {
				return nil, false
			}
			if e.Kind == "mouse_move_rel" {
				ops = append(ops, Input{Flags: move, DX: int32(*e.DX), DY: int32(*e.DY)})
			} else {
				if *e.DY != 0 {
					ops = append(ops, Input{Flags: wheel, Data: int32(*e.DY)})
				}
				if *e.DX != 0 {
					ops = append(ops, Input{Flags: hWheel, Data: int32(*e.DX)})
				}
			}
		case "mouse_button":
			flag, ok := buttons[e.Button]
			if !ok {
				return nil, false
			}
			down, up := Input{Flags: flag}, Input{Flags: flag << 1}
			switch e.Action {
			case "down":
				ops = append(ops, down)
			case "up":
				ops = append(ops, up)
			case "click":
				ops = append(ops, down, up)
			case "dblclick":
				ops = append(ops, down, up, down, up)
			default:
				return nil, false
			}
		case "key":
			if e.VK < 1 || e.VK > 254 || len(e.Modifiers) > 4 {
				return nil, false
			}
			start := len(ops)
			var seen [256]bool
			for _, name := range e.Modifiers {
				mod, ok := modifiers[name]
				if !ok || seen[mod] {
					return nil, false
				}
				seen[mod] = true
				if !p.held(mod) && int(mod) != e.VK {
					ops = append(ops, key(mod, false))
				}
			}
			count := len(ops) - start
			vk := uint16(e.VK)
			switch e.Action {
			case "down":
				ops = append(ops, key(vk, false))
			case "up":
				ops = append(ops, key(vk, true))
			case "tap":
				ops = append(ops, key(vk, false), key(vk, true))
			default:
				return nil, false
			}
			if vk == 0x2e && seen[0x11] && seen[0x12] {
				return nil, false
			}
			for j := count - 1; j >= 0; j-- {
				ops = append(ops, key(ops[start+j].VK, true))
			}
			for _, op := range ops[start:] {
				p.track(op)
				if p.keys[0x2e] && p.held(0x11) && p.held(0x12) {
					return nil, false
				}
			}
		case "text":
			if e.Text == "" || !utf8.ValidString(e.Text) || strings.ContainsRune(e.Text, 0) {
				return nil, false
			}
			units := utf16.Encode([]rune(e.Text))
			if len(units) > 512 {
				return nil, false
			}
			for _, u := range units {
				ops = append(ops, Input{Keyboard: true, Scan: u, Flags: keyUnicode}, Input{Keyboard: true, Scan: u, Flags: keyUnicode | keyUp})
			}
		default:
			return nil, false
		}
	}
	return ops, true
}
