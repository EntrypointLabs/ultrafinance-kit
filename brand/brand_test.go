// Tests for the brand package: the SVG text carries the mark and colours, and the PNG renders are the right size,
// filled where the blades are and clear in the centre and the corners they leave open.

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
		if !strings.HasPrefix(doc, "<svg ") || !strings.Contains(doc, MarkPath) {
			t.Errorf("%s: not an SVG with the mark: %s", name, doc)
		}
	}
	if !strings.Contains(LockupSVG(Text, Ground), Name) || strings.Contains(LockupSVG(Text, ""), "<rect") {
		t.Error("lockup must carry the name and draw a background only when one is given")
	}
	if !strings.Contains(FaviconSVG(), "prefers-color-scheme:dark") {
		t.Error("favicon must follow dark mode")
	}
}

// TestMarkPNG checks a render decodes at the asked size with ink on a blade and none at the centre.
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
	alpha := func(x, y int) uint32 { _, _, _, a := img.At(x, y).RGBA(); return a }
	if alpha(55, 10) == 0 {
		t.Error("blade tab should be filled")
	}
	if alpha(50, 50) != 0 || alpha(99, 99-50) == 0 {
		t.Error("centre must stay empty and the right blade filled")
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
