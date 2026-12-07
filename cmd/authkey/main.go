// Prints a fresh ML-DSA-65 service signing key for AUTH_SIGNING_KEY, as a base64 seed and as a PKCS #8 PEM block,
// with a dated key id for AUTH_SIGNING_KEY_ID. Run it with
// go run github.com/EntrypointLabs/ultrafinance-kit/cmd/authkey [service] and store the output in the secret store.

// Command authkey generates the ML-DSA-65 key a service signs its service tokens with.
package main

import (
	"crypto/mldsa"
	"crypto/x509"
	"encoding/base64"
	"encoding/pem"
	"fmt"
	"io"
	"os"
	"time"
)

// main prints a new key for the service named in the first argument, or "service" when none is given.
func main() {
	service := "service"
	if len(os.Args) > 1 {
		service = os.Args[1]
	}
	if err := generate(os.Stdout, service, time.Now()); err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(1)
	}
}

// generate writes a new ML-DSA-65 key for service as env lines and a PEM block.
func generate(w io.Writer, service string, now time.Time) error {
	key, err := mldsa.GenerateKey(mldsa.MLDSA65())
	if err != nil {
		return fmt.Errorf("authkey: generating key: %w", err)
	}
	der, err := x509.MarshalPKCS8PrivateKey(key)
	if err != nil {
		return fmt.Errorf("authkey: encoding key: %w", err)
	}
	_, err = fmt.Fprintf(w, "AUTH_SIGNING_KEY=%s\nAUTH_SIGNING_KEY_ID=%s-%s\n\n%s",
		base64.StdEncoding.EncodeToString(key.Bytes()), service, now.UTC().Format("20060102"),
		pem.EncodeToMemory(&pem.Block{Type: "PRIVATE KEY", Bytes: der}))
	return err
}
