// Draws the mark into a PNG with the standard library alone, for places that cannot show SVG such as email.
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

// point is one corner of a blade on the 100 unit square.
type point struct{ x, y float64 }

// blades are the four blades of the mark, corner by corner, matching MarkPath.
var blades = [4][4]point{
	{{46, 46}, {0, 0}, {66, 0}, {66, 20}},
	{{54, 46}, {100, 0}, {100, 66}, {80, 66}},
	{{54, 54}, {100, 100}, {34, 100}, {34, 80}},
	{{46, 54}, {0, 100}, {0, 34}, {20, 34}},
}

// MarkPNG draws the mark in fg on a size x size square, leaving pad (a fraction of the side) clear on every edge; bg nil leaves the square transparent.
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

// coverage returns the share of the pixel at px, py that falls inside the mark.
func coverage(px, py int, offset, markSide float64) float64 {
	inside := 0
	for sy := range samples {
		for sx := range samples {
			x := (float64(px) + (float64(sx)+0.5)/samples - offset) / markSide * 100
			y := (float64(py) + (float64(sy)+0.5)/samples - offset) / markSide * 100
			if inMark(x, y) {
				inside++
			}
		}
	}
	return float64(inside) / (samples * samples)
}

// inMark reports whether the point x, y on the 100 unit square lies inside any blade.
func inMark(x, y float64) bool {
	for _, b := range blades {
		if inPolygon(b[:], x, y) {
			return true
		}
	}
	return false
}

// inPolygon reports whether x, y lies inside the polygon, by counting edge crossings to the right.
func inPolygon(poly []point, x, y float64) bool {
	in := false
	for i, j := 0, len(poly)-1; i < len(poly); j, i = i, i+1 {
		a, b := poly[i], poly[j]
		if (a.y > y) != (b.y > y) && x < (b.x-a.x)*(y-a.y)/(b.y-a.y)+a.x {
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
