// Package brand is the UltraFinance mark, its lockups and colours as SVG text, built from MarkShapes so every copy
// matches. MarkSVG, LockupSVG and FaviconSVG return whole SVG documents ready to save or serve.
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

// MarkShapes is the mark on a 32 unit square: a solid top bar, a faded bottom bar and a dot, with the ring around the dot cut out of both bars.
const MarkShapes = `<path d="M8 3H24A5 5 0 0 1 29 8V10A5 5 0 0 1 24 15H21.103A5.2 5.2 0 0 0 10.897 15H8A5 5 0 0 1 3 10V8A5 5 0 0 1 8 3Z"/>` +
	`<path opacity=".38" d="M8 17H10.897A5.2 5.2 0 0 0 21.103 17H24A5 5 0 0 1 29 22V24A5 5 0 0 1 24 29H8A5 5 0 0 1 3 24V22A5 5 0 0 1 8 17Z"/>` +
	`<circle cx="16" cy="16" r="3.4"/>`

// MarkSVG returns the mark alone on its 32 unit square, filled with the given colour.
func MarkSVG(fill string) string {
	return fmt.Sprintf(`<svg xmlns="http://www.w3.org/2000/svg" viewBox="0 0 32 32"><g fill="%s">%s</g></svg>`, fill, MarkShapes)
}

// LockupSVG returns the horizontal lockup, the mark and the name, in the given colour on the given background, or on none when bg is empty.
func LockupSVG(fill, bg string) string {
	rect := ""
	if bg != "" {
		rect = fmt.Sprintf(`<rect width="720" height="128" fill="%s"/>`, bg)
	}
	return fmt.Sprintf(`<svg xmlns="http://www.w3.org/2000/svg" viewBox="0 0 720 128">%s<g fill="%s"><g transform="translate(10.25 12) scale(3.25)">%s</g>`+
		`<text x="132" y="96" font-family="Geist, Inter, sans-serif" font-weight="600" font-size="108" letter-spacing="-3.8">%s</text></g></svg>`,
		rect, fill, MarkShapes, Name)
}

// FaviconSVG returns the mark with the clear space around it, dark on light pages and light on dark ones.
func FaviconSVG() string {
	return fmt.Sprintf(`<svg xmlns="http://www.w3.org/2000/svg" viewBox="0 0 32 32">`+
		`<style>g{fill:%s}@media (prefers-color-scheme:dark){g{fill:%s}}</style><g>%s</g></svg>`, Ground, Text, MarkShapes)
}
