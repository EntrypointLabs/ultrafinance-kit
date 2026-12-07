package main

import (
	"bytes"
	"strings"
	"testing"
	"time"

	"github.com/EntrypointLabs/ultrafinance-kit/auth"
)

// TestGenerate checks both printed forms of the key load as an ML-DSA-65 signer and the key id is dated.
func TestGenerate(t *testing.T) {
	var out bytes.Buffer
	if err := generate(&out, "routing", time.Date(2026, 12, 4, 0, 0, 0, 0, time.UTC)); err != nil {
		t.Fatal(err)
	}
	lines := strings.SplitN(out.String(), "\n", 4)
	seed := strings.TrimPrefix(lines[0], "AUTH_SIGNING_KEY=")
	if lines[1] != "AUTH_SIGNING_KEY_ID=routing-20261204" {
		t.Fatalf("key id line = %q", lines[1])
	}
	for _, key := range []string{seed, lines[3]} {
		if _, err := auth.NewSigner("routing", key, "routing-20261204"); err != nil {
			t.Fatalf("printed key does not load: %v", err)
		}
	}
}
