package winres

import (
	"bytes"
	"image"
	"image/color"
	"image/png"
	"math"
)

// PaneIcon rasterizes the 108-unit Android artwork directly at each shell size.
// Snap the pane edges to pixels so the two gutters stay clear at small sizes.
func PaneIcon() ([]byte, error) {
	sizes := []int{16, 20, 24, 32, 48, 64, 128, 256}
	ico := make([]byte, 6+16*len(sizes))
	le.PutUint16(ico[2:], 1)
	le.PutUint16(ico[4:], uint16(len(sizes)))
	for i, n := range sizes {
		img := image.NewNRGBA(image.Rect(0, 0, n, n))
		half := float64(n) / 2
		radius := .22 * float64(n)
		snap := func(x float64) int { return int(math.Round(x * float64(n) / 108)) }
		for y := range n {
			for x := range n {
				// Distance to the rounded square, with a one-pixel coverage ramp.
				dx := math.Max(0, math.Abs(float64(x)+.5-half)-half+radius)
				dy := math.Max(0, math.Abs(float64(y)+.5-half)-half+radius)
				coverage := min(1., max(0., radius+.5-math.Hypot(dx, dy)))
				c := color.NRGBA{0, 0x6b, 0x59, uint8(math.Round(255 * coverage))}
				if y >= snap(30) && y < snap(78) {
					left := x >= snap(28) && x < snap(49)
					right := x >= snap(55) && x < snap(80)
					switch {
					case left || right && y < snap(56):
						c = color.NRGBA{255, 255, 255, 255}
					case right && y >= snap(62):
						c = color.NRGBA{0x85, 0xe2, 0xbd, 255}
					}
				}
				img.SetNRGBA(x, y, c)
			}
		}
		var buf bytes.Buffer
		if err := png.Encode(&buf, img); err != nil {
			return nil, err
		}
		e := ico[6+i*16:]
		e[0], e[1] = byte(n), byte(n) // 256 is represented by zero
		le.PutUint16(e[4:], 1)
		le.PutUint16(e[6:], 32)
		le.PutUint32(e[8:], uint32(buf.Len()))
		le.PutUint32(e[12:], uint32(len(ico)))
		ico = append(ico, buf.Bytes()...)
	}
	return ico, nil
}
