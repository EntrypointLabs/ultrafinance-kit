// Package pqtls is the shared TLS client setting: TLS 1.2 at least (Go agrees TLS 1.3 whenever the peer offers it,
// and only TLS 1.3 carries the hybrid groups), and an explicit group list with the hybrid ML-KEM groups first and the
// classical groups after them. Transport clones the standard HTTP transport once with that setting and shares it, so
// every client keeps one connection pool. Client returns an HTTP client with a timeout on top of it.
package pqtls

import (
	"crypto/tls"
	"net/http"
	"slices"
	"sync"
	"time"
)

// Groups lists the key exchange groups offered, hybrid post-quantum ones first; Go picks among them by its own order.
var Groups = []tls.CurveID{
	tls.X25519MLKEM768,
	tls.SecP256r1MLKEM768,
	tls.SecP384r1MLKEM1024,
	tls.X25519,
	tls.CurveP256,
	tls.CurveP384,
}

// Config returns a fresh TLS client setting for serverName with the hybrid groups pinned and TLS 1.2 as the floor.
func Config(serverName string) *tls.Config {
	return &tls.Config{
		MinVersion:       tls.VersionTLS12,
		CurvePreferences: slices.Clone(Groups),
		ServerName:       serverName,
	}
}

// shared is the one HTTP transport built from the standard one with Config applied.
var shared = sync.OnceValue(func() *http.Transport {
	t := http.DefaultTransport.(*http.Transport).Clone()
	t.TLSClientConfig = Config("")
	return t
})

// Transport returns the shared HTTP transport whose TLS setting offers the hybrid post-quantum groups.
func Transport() *http.Transport {
	return shared()
}

// Client returns an HTTP client on the shared transport that gives up after timeout.
func Client(timeout time.Duration) *http.Client {
	return &http.Client{Timeout: timeout, Transport: Transport()}
}

// PostQuantum reports whether a negotiated group is one of the hybrid post-quantum groups.
func PostQuantum(id tls.CurveID) bool {
	switch id {
	case tls.X25519MLKEM768, tls.SecP256r1MLKEM768, tls.SecP384r1MLKEM1024:
		return true
	}
	return false
}
