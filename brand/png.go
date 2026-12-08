// Draws the mark into a PNG with the standard library alone, for places that cannot show SVG such as email.
// Each pixel is sampled 4 x 4 times against the bars and the dot, so the edges are smooth at every size.

package brand

import (
	"bytes"
	"fmt"
	"image"
	"image/color"
	"image/png"
	"math"
)

// samples is how many points per side each pixel is tested at.
const samples = 4

// These place the mark's ink on its 32 unit square: where it starts and how wide it is, the dot and the ring cut around it.
const (
	inkStart   = 3.0
	inkSide    = 26.0
	centre     = 16.0
	dotRadius  = 3.4
	holeRadius = 5.2
	barRadius  = 5.0
)

// bar is one rounded bar of the mark on the 32 unit square and how strongly it is inked.
type bar struct{ x0, y0, x1, y1, ink float64 }

// bars are the solid top bar and the faded bottom bar, matching MarkShapes.
var bars = [2]bar{
	{x0: 3, y0: 3, x1: 29, y1: 15, ink: 1},
	{x0: 3, y0: 17, x1: 29, y1: 29, ink: 0.38},
}

// MarkPNG draws the mark in fg on a size x size square, leaving pad (a fraction of the side) clear around its ink on every edge; bg nil leaves the square transparent.
func MarkPNG(size int, pad float64, fg color.Color, bg color.Color) ([]byte, error) {
	img := image.NewNRGBA(image.Rect(0, 0, size, size))
	fr, fgG, fb, _ := toNRGBA(fg)
	markSide := float64(size) * (1 - 2*pad)
	offset := float64(size) * pad
	for py := range size {
		for px := range size {
			cover := coverage(px, py, offset, markSide)
			img.SetNRGBA(px, py, blend(cover, color.NRGBA{fr, fgG, fb, 255}, bg))
		}
	}
	var buf bytes.Buffer
	if err := png.Encode(&buf, img); err != nil {
		return nil, err
	}
	return buf.Bytes(), nil
}

// coverage returns how much ink covers the pixel at px, py, counting the faded bar at its own strength.
func coverage(px, py int, offset, markSide float64) float64 {
	ink := 0.0
	for sy := range samples {
		for sx := range samples {
			x := inkStart + (float64(px)+(float64(sx)+0.5)/samples-offset)/markSide*inkSide
			y := inkStart + (float64(py)+(float64(sy)+0.5)/samples-offset)/markSide*inkSide
			ink += inkAt(x, y)
		}
	}
	return ink / (samples * samples)
}

// inkAt returns how strongly the point x, y on the 32 unit square is inked: the dot is solid, the ring is clear, and the bars carry their own strength.
func inkAt(x, y float64) float64 {
	d := math.Hypot(x-centre, y-centre)
	if d <= dotRadius {
		return 1
	}
	if d < holeRadius {
		return 0
	}
	for _, b := range bars {
		if inRoundedBar(b, x, y) {
			return b.ink
		}
	}
	return 0
}

// inRoundedBar reports whether x, y lies inside the bar once its corners are rounded.
func inRoundedBar(b bar, x, y float64) bool {
	if x < b.x0 || x > b.x1 || y < b.y0 || y > b.y1 {
		return false
	}
	nx := min(max(x, b.x0+barRadius), b.x1-barRadius)
	ny := min(max(y, b.y0+barRadius), b.y1-barRadius)
	return math.Hypot(x-nx, y-ny) <= barRadius
}

// blend mixes the mark colour over the background by the coverage, or sets it as alpha when there is no background.
func blend(cover float64, fg color.NRGBA, bg color.Color) color.NRGBA {
	if bg == nil {
		return color.NRGBA{fg.R, fg.G, fg.B, uint8(cover*255 + 0.5)}
	}
	br, bgG, bb, _ := toNRGBA(bg)
	mix := func(f, b uint8) uint8 { return uint8(float64(f)*cover + float64(b)*(1-cover) + 0.5) }
	return color.NRGBA{mix(fg.R, br), mix(fg.G, bgG), mix(fg.B, bb), 255}
}

// toNRGBA returns the colour's 8-bit red, green, blue and alpha without premultiplying.
func toNRGBA(c color.Color) (r, g, b, a uint8) {
	n := color.NRGBAModel.Convert(c).(color.NRGBA)
	return n.R, n.G, n.B, n.A
}

// Hex turns a #RRGGBB colour into an opaque color.NRGBA, so the colour constants can be drawn; anything else gives black.
func Hex(s string) color.NRGBA {
	var r, g, b uint8
	if _, err := fmt.Sscanf(s, "#%02x%02x%02x", &r, &g, &b); err != nil {
		return color.NRGBA{A: 255}
	}
	return color.NRGBA{r, g, b, 255}
}
