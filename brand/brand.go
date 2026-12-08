// Package brand is the UltraFinance pinwheel mark, its lockups and colours as SVG text, built from MarkPath so every
// copy matches. MarkSVG, LockupSVG and FaviconSVG return whole SVG documents ready to save or serve.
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

// MarkPath is the pinwheel: four blades on a 100 unit square, one path so every copy matches.
const MarkPath = "M46 46L0 0H66V20ZM54 46L100 0V66H80ZM54 54L100 100H34V80ZM46 54L0 100V34H20Z"

// MarkShapes is the mark as SVG shapes, for documents that set their own fill.
const MarkShapes = `<path d="` + MarkPath + `"/>`

// markViewBox frames the mark with a 6 unit margin so its points do not touch the edge.
const markViewBox = "-6 -6 112 112"

// iconMark is how much of a small icon's side the mark spans, larger than on the profile picture so it reads at 16 px.
const iconMark = 0.64

// MarkSVG returns the mark alone with its margin, filled with the given colour.
func MarkSVG(fill string) string {
	return fmt.Sprintf(`<svg xmlns="http://www.w3.org/2000/svg" viewBox="%s"><g fill="%s">%s</g></svg>`, markViewBox, fill, MarkShapes)
}

// LockupSVG returns the mark and the name in the given colour on the given background, or none when bg is empty; the name is fitted to a fixed width so a fallback font never clips it.
func LockupSVG(fill, bg string) string {
	rect := ""
	if bg != "" {
		rect = fmt.Sprintf(`<rect width="720" height="128" fill="%s"/>`, bg)
	}
	return fmt.Sprintf(`<svg xmlns="http://www.w3.org/2000/svg" viewBox="0 0 720 128">%s<g fill="%s"><g transform="translate(20 22) scale(.84)">%s</g>`+
		`<text x="132" y="96" font-family="Geist, Inter, sans-serif" font-weight="600" font-size="108" letter-spacing="-3.8" textLength="560" lengthAdjust="spacingAndGlyphs">%s</text></g></svg>`,
		rect, fill, MarkShapes, Name)
}

// FaviconSVG returns the app icon: the white pinwheel on the brand blue, as on the profile picture.
func FaviconSVG() string {
	return fmt.Sprintf(`<svg xmlns="http://www.w3.org/2000/svg" viewBox="0 0 100 100"><rect width="100" height="100" fill="%s"/>`+
		`<g fill="#FFFFFF" transform="translate(%g %g) scale(%g)">%s</g></svg>`, Blue, 50-iconMark*50, 50-iconMark*50, iconMark, MarkShapes)
}
