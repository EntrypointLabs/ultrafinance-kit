// Package main is the brandassets command. It writes every logo file the sites and the email layout need into one
// folder, drawn from the brand package: SVG marks, lockups and favicon, PNG app icons, and email/logo.png and
// email/logo-dark.png at twice display size. Run it with
// go run github.com/EntrypointLabs/ultrafinance-kit/cmd/brandassets <folder>.
package main

import (
	"fmt"
	"image/color"
	"os"
	"path/filepath"

	"github.com/EntrypointLabs/ultrafinance-kit/brand"
)

// pngAsset is one PNG to draw: its path, size, padding and colours.
type pngAsset struct {
	path   string
	size   int
	pad    float64
	fg, bg color.Color
}

// main writes the files into the folder named in the first argument, or the current folder.
func main() {
	dir := "."
	if len(os.Args) > 1 {
		dir = os.Args[1]
	}
	if err := write(dir); err != nil {
		fmt.Fprintln(os.Stderr, "brandassets:", err)
		os.Exit(1)
	}
}

// write draws every asset into dir, making folders as needed.
func write(dir string) error {
	svgs := map[string]string{
		"favicon.svg":               brand.FaviconSVG(),
		"brand/mark.svg":            brand.MarkSVG(brand.Ground),
		"brand/mark-reversed.svg":   brand.MarkSVG(brand.Text),
		"brand/lockup.svg":          brand.LockupSVG(brand.Ground, ""),
		"brand/lockup-reversed.svg": brand.LockupSVG(brand.Text, brand.Ground),
		"brand/logo-light.svg":      brand.LockupSVG(brand.Ground, ""),
		"brand/logo-dark.svg":       brand.LockupSVG(brand.Text, ""),
	}
	for path, doc := range svgs {
		if err := save(filepath.Join(dir, path), []byte(doc)); err != nil {
			return err
		}
	}
	ground, text, white, blue := brand.Hex(brand.Ground), brand.Hex(brand.Text), brand.Hex("#FFFFFF"), brand.Hex(brand.Blue)
	pngs := []pngAsset{
		{"favicon-32.png", 32, 0.18, white, blue},
		{"apple-touch-icon.png", 180, 0.28, white, blue},
		{"icon-192.png", 192, 0.28, white, blue},
		{"icon-512.png", 512, 0.28, white, blue},
		{"email/logo.png", 40, 0.05, ground, nil},
		{"email/logo-dark.png", 40, 0.05, text, nil},
	}
	for _, a := range pngs {
		data, err := brand.MarkPNG(a.size, a.pad, a.fg, a.bg)
		if err != nil {
			return err
		}
		if err := save(filepath.Join(dir, a.path), data); err != nil {
			return err
		}
	}
	return nil
}

// save writes data to path after making its folder.
func save(path string, data []byte) error {
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		return err
	}
	return os.WriteFile(path, data, 0o644)
}
