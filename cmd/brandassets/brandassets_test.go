// Tests for the brandassets command: one run writes every file the sites and the email layout expect.

package main

import (
	"os"
	"path/filepath"
	"testing"
)

// TestWrite checks every expected file is written and not empty.
func TestWrite(t *testing.T) {
	dir := t.TempDir()
	if err := write(dir); err != nil {
		t.Fatal(err)
	}
	for _, name := range []string{
		"favicon.svg", "favicon-32.png", "apple-touch-icon.png", "icon-192.png", "icon-512.png",
		"email/logo.png", "email/logo-dark.png", "brand/mark.svg", "brand/mark-reversed.svg", "brand/lockup.svg", "brand/lockup-reversed.svg",
	} {
		info, err := os.Stat(filepath.Join(dir, name))
		if err != nil || info.Size() == 0 {
			t.Errorf("%s missing or empty: %v", name, err)
		}
	}
}
