// Draws the pinwheel into a PNG with the standard library alone, for places that cannot show SVG such as email.
// Each pixel is sampled 4 x 4 times against the four blades, so the edges are smooth at every size.

package brand

import (
	"bytes"
	"fmt"
	"image"
	"image/color"
	"image/png"
)

// samples is how many points per side each pixel is tested at.
const samples = 4

// markSide is the side of the square the blades are drawn on, matching MarkPath.
const markSide = 100.0

// point is a corner of a blade on the 100 unit square.
type point struct{ x, y float64 }

// blades are the four pinwheel blades, the same corners as MarkPath.
var blades = [4][4]point{
	{{46, 46}, {0, 0}, {66, 0}, {66, 20}},
	{{54, 46}, {100, 0}, {100, 66}, {80, 66}},
	{{54, 54}, {100, 100}, {34, 100}, {34, 80}},
	{{46, 54}, {0, 100}, {0, 34}, {20, 34}},
}

// MarkPNG draws the mark in fg on a size x size square, leaving pad (a fraction of the side) clear around its ink on every edge; bg nil leaves the square transparent.
func MarkPNG(size int, pad float64, fg color.Color, bg color.Color) ([]byte, error) {
	img := image.NewNRGBA(image.Rect(0, 0, size, size))
	fr, fgG, fb, _ := toNRGBA(fg)
	inkSide := float64(size) * (1 - 2*pad)
	offset := float64(size) * pad
	for py := range size {
		for px := range size {
			cover := coverage(px, py, offset, inkSide)
			img.SetNRGBA(px, py, blend(cover, color.NRGBA{fr, fgG, fb, 255}, bg))
		}
	}
	var buf bytes.Buffer
	if err := png.Encode(&buf, img); err != nil {
		return nil, err
	}
	return buf.Bytes(), nil
}

// coverage returns the share of the pixel at px, py that falls on a blade.
func coverage(px, py int, offset, inkSide float64) float64 {
	hits := 0
	for sy := range samples {
		for sx := range samples {
			x := (float64(px) + (float64(sx)+0.5)/samples - offset) / inkSide * markSide
			y := (float64(py) + (float64(sy)+0.5)/samples - offset) / inkSide * markSide
			if onBlade(x, y) {
				hits++
			}
		}
	}
	return float64(hits) / (samples * samples)
}

// onBlade reports whether x, y on the 100 unit square lies inside any blade.
func onBlade(x, y float64) bool {
	for _, b := range blades {
		if inside(b, x, y) {
			return true
		}
	}
	return false
}

// inside reports whether x, y lies inside the four-cornered blade, by counting edge crossings to its right.
func inside(b [4]point, x, y float64) bool {
	in := false
	for i, j := 0, len(b)-1; i < len(b); j, i = i, i+1 {
		p, q := b[i], b[j]
		if (p.y > y) != (q.y > y) && x < (q.x-p.x)*(y-p.y)/(q.y-p.y)+p.x {
			in = !in
		}
	}
	return in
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
