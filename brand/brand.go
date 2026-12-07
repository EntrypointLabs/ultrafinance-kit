// The UltraFinance mark, its lockups and colours as SVG text, built from the blade so every copy matches.
// MarkSVG, LockupSVG and FaviconSVG return whole SVG documents ready to save or serve.

package brand

import "fmt"

// Name is the product name, always written this way.
const Name = "UltraFinance"

// These are the identity colours: the ground, the surface, the text and the one blue for primary actions.
const (
	Ground  = "#0D0D0D"
	Surface = "#161616"
	Text    = "#F5F5F4"
	Blue    = "#3B6FF6"
)

// MarkPath is the four blades of the mark as one path on a 100 unit square.
const MarkPath = "M46 46L0 0H66V20ZM54 46L100 0V66H80ZM54 54L100 100H34V80ZM46 54L0 100V34H20Z"

// MarkSVG returns the mark alone on a 100 unit square, filled with the given colour.
func MarkSVG(fill string) string {
	return fmt.Sprintf(`<svg xmlns="http://www.w3.org/2000/svg" viewBox="0 0 100 100"><path fill="%s" d="%s"/></svg>`, fill, MarkPath)
}

// LockupSVG returns the horizontal lockup, the mark and the name, in the given colour on the given background, or on none when bg is empty.
func LockupSVG(fill, bg string) string {
	rect := ""
	if bg != "" {
		rect = fmt.Sprintf(`<rect width="720" height="128" fill="%s"/>`, bg)
	}
	return fmt.Sprintf(`<svg xmlns="http://www.w3.org/2000/svg" viewBox="0 0 720 128">%s<g fill="%s"><path transform="translate(20 22) scale(.84)" d="%s"/>`+
		`<text x="132" y="96" font-family="Geist, Inter, sans-serif" font-weight="600" font-size="108" letter-spacing="-3.8">%s</text></g></svg>`,
		rect, fill, MarkPath, Name)
}

// FaviconSVG returns the mark with the clear space around it, dark on light pages and light on dark ones.
func FaviconSVG() string {
	return fmt.Sprintf(`<svg xmlns="http://www.w3.org/2000/svg" viewBox="-6 -6 112 112">`+
		`<style>path{fill:%s}@media (prefers-color-scheme:dark){path{fill:%s}}</style><path d="%s"/></svg>`, Ground, Text, MarkPath)
}
