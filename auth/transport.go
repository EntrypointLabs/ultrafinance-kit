package auth

import (
	"fmt"
	"net/http"

	"github.com/EntrypointLabs/ultrafinance-kit/pqtls"
)

// Transport wraps an HTTP client so every outgoing request carries a service token for the given receiver, holding
// any permission scopes given.
func Transport(signer *Signer, audience string, base http.RoundTripper, scopes ...string) http.RoundTripper {
	if base == nil {
		base = pqtls.Transport()
	}
	return &transport{signer: signer, audience: audience, base: base, scopes: scopes}
}

// transport is the HTTP sender that adds service tokens to requests.
type transport struct {
	signer   *Signer
	audience string
	base     http.RoundTripper
	scopes   []string
}

// This line makes the build fail if transport stops being a valid HTTP sender.
var _ http.RoundTripper = (*transport)(nil)

// RoundTrip adds a fresh service token to a copy of the request and sends it.
func (t *transport) RoundTrip(r *http.Request) (*http.Response, error) {
	token, err := t.signer.ServiceTokenWithScopes(t.audience, t.scopes...)
	if err != nil {
		if r.Body != nil {
			_ = r.Body.Close()
		}
		return nil, fmt.Errorf("auth: outbound service token: %w", err)
	}
	out := r.Clone(r.Context())
	out.Header.Set("Authorization", "Bearer "+token)
	return t.base.RoundTrip(out)
}
