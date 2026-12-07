// Makes this service's tokens: short-lived service tokens cached per audience and scope set, and optional user
// tokens, all signed with one ML-DSA-65 key and its id. The public keys, including older ones kept during a key
// change, are served as an AKP JWKS at JWKSPath for other services to fetch.

package auth

import (
	"crypto/mldsa"
	"crypto/rand"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/lestrrat-go/jwx/v3/jwt"
)

// These set where public keys are served and how long issued tokens last.
const (
	JWKSPath            = "/.well-known/jwks.json"
	serviceTokenTTL     = 60 * time.Second
	tokenRefreshMargin  = serviceTokenTTL / 3
	defaultUserTokenTTL = time.Hour
)

// SignerOption changes how a Signer is set up.
type SignerOption func(*signerOptions)

// signerOptions collects the choices made by SignerOption values.
type signerOptions struct {
	publicKeys []publicKey
	user       *userTokens
}

// publicKey is an extra public key to publish, with its id.
type publicKey struct {
	kid string
	key *mldsa.PublicKey
}

// userTokens holds the settings for making user tokens.
type userTokens struct {
	issuer   string
	ttl      time.Duration
	audience []string
}

// WithPublicKey also publishes an older ML-DSA-65 public key so tokens signed with it keep working during a key change.
func WithPublicKey(kid string, key *mldsa.PublicKey) SignerOption {
	return func(o *signerOptions) {
		o.publicKeys = append(o.publicKeys, publicKey{kid: kid, key: key})
	}
}

// WithUserTokens lets the Signer make user tokens with the given issuer name, lifetime and receivers.
func WithUserTokens(issuer string, ttl time.Duration, audience ...string) SignerOption {
	return func(o *signerOptions) {
		o.user = &userTokens{issuer: issuer, ttl: ttl, audience: audience}
	}
}

// Signer makes ML-DSA-65 signed tokens for this service and publishes its public keys.
type Signer struct {
	service string
	kid     string
	key     *mldsa.PrivateKey
	jwks    []byte
	user    *userTokens
	now     func() time.Time

	mu     sync.Mutex
	tokens map[string]cachedToken
}

// cachedToken is a service token kept for reuse until near its expiry.
type cachedToken struct {
	raw       string
	expiresAt time.Time
}

// NewSigner reads the ML-DSA-65 private key, applies options and prepares the public key list to publish.
func NewSigner(service, privateKey, kid string, opts ...SignerOption) (*Signer, error) {
	if service == "" {
		return nil, errors.New("auth: signer service name is required")
	}
	if kid == "" {
		return nil, errors.New("auth: signer key id is required")
	}
	var o signerOptions
	for _, opt := range opts {
		opt(&o)
	}
	if err := o.user.validate(); err != nil {
		return nil, err
	}
	key, err := parseSigningKey(privateKey)
	if err != nil {
		return nil, err
	}
	jwks, err := marshalJWKS(append([]publicKey{{kid: kid, key: key.PublicKey()}}, o.publicKeys...))
	if err != nil {
		return nil, err
	}
	return &Signer{
		service: service,
		kid:     kid,
		key:     key,
		jwks:    jwks,
		user:    o.user,
		now:     time.Now,
		tokens:  make(map[string]cachedToken),
	}, nil
}

// validate checks the user token settings and fills in the default lifetime.
func (u *userTokens) validate() error {
	if u == nil {
		return nil
	}
	if u.issuer == "" || len(u.audience) == 0 || slices.Contains(u.audience, "") {
		return errors.New("auth: user tokens need an issuer and a non-empty audience")
	}
	if u.ttl < 0 || u.ttl > defaultUserLifetime {
		return fmt.Errorf("auth: user token ttl must be between 0 and %s", defaultUserLifetime)
	}
	if u.ttl == 0 {
		u.ttl = defaultUserTokenTTL
	}
	return nil
}

// ServiceToken returns a short-lived token for calling the named service.
func (s *Signer) ServiceToken(audience string) (string, error) {
	return s.ServiceTokenWithScopes(audience)
}

// ServiceTokenWithScopes returns a short-lived token with the given permission scopes, reusing a cached one when still fresh.
func (s *Signer) ServiceTokenWithScopes(audience string, scopes ...string) (string, error) {
	if audience == "" {
		return "", errors.New("auth: token audience is required")
	}
	if !validList(scopes) {
		return "", errors.New("auth: invalid scopes")
	}
	scopes = slices.Clone(scopes)
	slices.Sort(scopes)
	scopes = slices.Compact(scopes)
	scope := strings.Join(scopes, scopeSeparator)
	cacheKey := audience + "\x00" + scope

	now := s.now()
	s.mu.Lock()
	defer s.mu.Unlock()
	if t, ok := s.tokens[cacheKey]; ok && now.Before(t.expiresAt.Add(-tokenRefreshMargin)) {
		return t.raw, nil
	}
	expiresAt := now.Add(serviceTokenTTL)
	b := s.builder(s.service, now, expiresAt).Subject(s.service).Audience([]string{audience})
	if scope != "" {
		b = b.Claim(scopeClaim, scope)
	}
	raw, err := s.sign(b)
	if err != nil {
		return "", err
	}
	s.tokens[cacheKey] = cachedToken{raw: raw, expiresAt: expiresAt}
	return raw, nil
}

// UserToken makes a signed token for a user with their wallets and roles.
func (s *Signer) UserToken(subject string, wallets []string, roles ...string) (string, error) {
	if s.user == nil {
		return "", errors.New("auth: signer is not configured for user tokens")
	}
	if !validSubject(subject) {
		return "", errors.New("auth: invalid user subject")
	}
	if !validList(wallets) || !validList(roles) {
		return "", errors.New("auth: invalid wallets or roles")
	}
	now := s.now()
	b := s.builder(s.user.issuer, now, now.Add(s.user.ttl)).Subject(subject).Audience(slices.Clone(s.user.audience))
	if len(wallets) > 0 {
		b = b.Claim(walletsClaim, slices.Clone(wallets))
	}
	if len(roles) > 0 {
		b = b.Claim(rolesClaim, slices.Clone(roles))
	}
	return s.sign(b)
}

// JWKSHandler serves this service's public keys so others can check its tokens.
func (s *Signer) JWKSHandler() http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodGet && r.Method != http.MethodHead {
			w.Header().Set("Allow", "GET, HEAD")
			http.Error(w, http.StatusText(http.StatusMethodNotAllowed), http.StatusMethodNotAllowed)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		w.Header().Set("Cache-Control", "public, max-age=300")
		_, _ = w.Write(s.jwks)
	})
}

// builder starts a token with the issuer, time limits and a random id.
func (s *Signer) builder(issuer string, now, expiresAt time.Time) *jwt.Builder {
	return jwt.NewBuilder().
		Issuer(issuer).
		IssuedAt(now).
		NotBefore(now).
		Expiration(expiresAt).
		JwtID(rand.Text())
}

// sign finishes a token and signs it with the ML-DSA-65 private key.
func (s *Signer) sign(b *jwt.Builder) (string, error) {
	tok, err := b.Build()
	if err != nil {
		return "", fmt.Errorf("auth: building token: %w", err)
	}
	payload, err := json.Marshal(tok)
	if err != nil {
		return "", fmt.Errorf("auth: marshaling claims: %w", err)
	}
	return signCompact(s.key, s.kid, payload)
}

// marshalJWKS turns the public keys into the JSON document other services download.
func marshalJWKS(keys []publicKey) ([]byte, error) {
	out := make([]akpKey, 0, len(keys))
	seen := make(map[string]bool, len(keys))
	for _, k := range keys {
		if k.kid == "" || seen[k.kid] {
			return nil, fmt.Errorf("auth: public key ids must be unique and non-empty: %q", k.kid)
		}
		seen[k.kid] = true
		if k.key == nil || k.key.Parameters() != mldsa.MLDSA65() {
			return nil, fmt.Errorf("auth: public key %q is not ML-DSA-65", k.kid)
		}
		out = append(out, marshalAKP(k.kid, k.key))
	}
	b, err := json.Marshal(struct {
		Keys []akpKey `json:"keys"`
	}{Keys: out})
	if err != nil {
		return nil, fmt.Errorf("auth: marshaling jwks: %w", err)
	}
	return b, nil
}
