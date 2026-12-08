// Tests for the brand package: the SVG text carries the pinwheel and colours, and the PNG renders are the right size,
// solid on the blades and clear in the gaps between them and at the centre.

package brand

import (
	"bytes"
	"image"
	"image/png"
	"strings"
	"testing"
)

// TestSVG checks each SVG document holds the mark path and the colours it was asked for.
func TestSVG(t *testing.T) {
	for name, doc := range map[string]string{
		"mark":    MarkSVG(Ground),
		"lockup":  LockupSVG(Text, Ground),
		"favicon": FaviconSVG(),
	} {
		if !strings.HasPrefix(doc, "<svg ") || !strings.Contains(doc, MarkShapes) {
			t.Errorf("%s: not an SVG with the mark: %s", name, doc)
		}
	}
	if !strings.Contains(LockupSVG(Text, Ground), Name) || strings.Contains(LockupSVG(Text, ""), "<rect") {
		t.Error("lockup must carry the name and draw a background only when one is given")
	}
	if !strings.Contains(FaviconSVG(), `fill="`+Blue+`"`) || !strings.Contains(FaviconSVG(), `fill="#FFFFFF"`) {
		t.Error("favicon must be the white pinwheel on the brand blue")
	}
}

// TestMarkPNG checks a render decodes at the asked size with solid blades and clear gaps where the pinwheel puts them.
func TestMarkPNG(t *testing.T) {
	data, err := MarkPNG(100, 0, Hex(Ground), nil)
	if err != nil {
		t.Fatal(err)
	}
	img, err := png.Decode(bytes.NewReader(data))
	if err != nil {
		t.Fatal(err)
	}
	if img.Bounds() != image.Rect(0, 0, 100, 100) {
		t.Fatalf("size %v", img.Bounds())
	}
	alpha := func(x, y int) uint32 { _, _, _, a := img.At(x, y).RGBA(); return a >> 8 }
	for _, p := range [][2]int{{40, 10}, {90, 40}, {60, 90}, {10, 60}} {
		if alpha(p[0], p[1]) != 255 {
			t.Errorf("blade at %v should be solid", p)
		}
	}
	for _, p := range [][2]int{{50, 50}, {75, 10}, {90, 75}, {25, 90}, {10, 25}} {
		if alpha(p[0], p[1]) != 0 {
			t.Errorf("gap at %v must stay clear", p)
		}
	}
	solid, err := MarkPNG(40, 0.2, Hex(Text), Hex(Ground))
	if err != nil {
		t.Fatal(err)
	}
	img, _ = png.Decode(bytes.NewReader(solid))
	if r, g, b, _ := img.At(0, 0).RGBA(); r>>8 != 0x0D || g>>8 != 0x0D || b>>8 != 0x0D {
		t.Error("padding should show the background colour")
	}
}

// TestHex checks colours parse and bad input falls back to black.
func TestHex(t *testing.T) {
	if c := Hex(Blue); c.R != 0x3B || c.G != 0x6F || c.B != 0xF6 || c.A != 255 {
		t.Errorf("blue parsed as %v", c)
	}
	if c := Hex("nope"); c.R != 0 || c.A != 255 {
		t.Errorf("bad input gave %v", c)
	}
}
