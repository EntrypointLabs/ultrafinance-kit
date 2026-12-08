// Package auth signs and verifies service and staff JWTs. An incoming token's header must name a key id and an
// algorithm the issuer is configured for, and the key fetched for that id decides how the signature is checked:
// ML-DSA-65 keys only accept a plain alg, kid and typ header, other keys go through the JOSE library. Headers that
// name or embed their own key are refused, then the issuer's claim rules are applied.
package auth

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"slices"
	"strings"
	"time"

	"github.com/lestrrat-go/jwx/v3/jwa"
	"github.com/lestrrat-go/jwx/v3/jwk"
	"github.com/lestrrat-go/jwx/v3/jws"
	"github.com/lestrrat-go/jwx/v3/jwt"
	"go.uber.org/zap"
)

// These limit token size and how much clock difference is tolerated.
const (
	maxTokenSize     = 8 << 10
	defaultClockSkew = 30 * time.Second
)

// VerifierOption changes how a Verifier is set up.
type VerifierOption func(*Verifier)

// WithClockSkew sets how much clock difference between servers is allowed.
func WithClockSkew(d time.Duration) VerifierOption {
	return func(v *Verifier) {
		v.skew = max(d, 0)
	}
}

// WithLogger sets the logger used to record rejected requests.
func WithLogger(l *zap.Logger) VerifierOption {
	return func(v *Verifier) {
		if l == nil {
			l = zap.NewNop()
		}
		v.logger = l
	}
}

// Verifier checks incoming tokens against the trusted issuers.
type Verifier struct {
	fetcher  *JWKSFetcher
	skew     time.Duration
	logger   *zap.Logger
	validate map[string][]jwt.ValidateOption
}

// NewVerifier builds a Verifier and prepares the checks for each trusted issuer.
func NewVerifier(fetcher *JWKSFetcher, opts ...VerifierOption) *Verifier {
	v := &Verifier{fetcher: fetcher, skew: defaultClockSkew, logger: zap.NewNop()}
	for _, opt := range opts {
		opt(v)
	}
	v.validate = make(map[string][]jwt.ValidateOption, len(fetcher.issuers))
	for name, is := range fetcher.issuers {
		v.validate[name] = validateOptions(is.Issuer, v.skew)
	}
	return v
}

// validateOptions lists the token rules an issuer's tokens must follow.
func validateOptions(is Issuer, skew time.Duration) []jwt.ValidateOption {
	opts := []jwt.ValidateOption{
		jwt.WithIssuer(is.Name),
		jwt.WithAcceptableSkew(skew),
		jwt.WithRequiredClaim(jwt.ExpirationKey),
		jwt.WithRequiredClaim(jwt.IssuedAtKey),
		jwt.WithRequiredClaim(jwt.SubjectKey),
		jwt.WithRequiredClaim(jwt.AudienceKey),
		jwt.WithMaxDelta(is.MaxLifetime, jwt.ExpirationKey, jwt.IssuedAtKey),
	}
	if is.Kind == Service {
		opts = append(opts,
			jwt.WithSubject(is.Name),
			jwt.WithRequiredClaim(jwt.NotBeforeKey),
			jwt.WithRequiredClaim(jwt.JwtIDKey),
		)
	}
	return opts
}

// Verify checks a token's format, signature and rules and returns who sent it. The signing method comes from the
// issuer's configured list and the key's own method, never from the token alone.
func (v *Verifier) Verify(ctx context.Context, raw string) (*Claims, error) {
	if raw == "" {
		return nil, unauthenticated(reasonMissingToken, nil)
	}
	if len(raw) > maxTokenSize {
		return nil, unauthenticated(reasonTokenTooLarge, nil)
	}
	parts := strings.Split(raw, ".")
	if len(parts) != 3 {
		return nil, unauthenticated(reasonMalformed, nil)
	}
	head, err := parseHeader(parts[0])
	if err != nil {
		return nil, unauthenticated(reasonMalformed, err)
	}
	if head.Alg == "" {
		return nil, unauthenticated(reasonAlgorithm, nil)
	}
	if head.Kid == "" {
		return nil, unauthenticated(reasonMissingKeyID, nil)
	}
	payload, err := base64.RawURLEncoding.DecodeString(parts[1])
	if err != nil {
		return nil, unauthenticated(reasonMalformed, err)
	}
	tok, err := jwt.Parse(payload, jwt.WithVerify(false), jwt.WithValidate(false),
		jwt.WithTypedClaim(walletsClaim, []string{}),
		jwt.WithTypedClaim(rolesClaim, []string{}),
		jwt.WithTypedClaim(scopeClaim, ""),
	)
	if err != nil {
		return nil, unauthenticated(reasonMalformed, err)
	}
	name, _ := tok.Issuer()
	is, ok := v.fetcher.issuers[name]
	if !ok {
		return nil, unauthenticated(reasonUnknownIssuer, nil)
	}
	if !slices.Contains(is.algs, head.Alg) {
		return nil, unauthenticated(reasonAlgorithm, nil)
	}
	key, err := v.fetcher.GetKey(ctx, name, head.Kid)
	if err != nil {
		return nil, unauthenticated(reasonUnknownKey, err)
	}
	if err := verifySignature(key, head, raw); err != nil {
		return nil, err
	}
	if err := jwt.Validate(tok, v.validate[name]...); err != nil {
		return nil, unauthenticated(reasonClaims, err)
	}
	return claimsOf(tok, is)
}

// header is the part of a token's protected header the verifier reads.
type header struct {
	Alg    string
	Kid    string
	Typ    string
	fields int
}

// refusedHeaders are header fields that would let a token pick its own key or change how it is read.
var refusedHeaders = []string{"crit", "jku", "jwk", "x5u", "x5c", "b64"}

// parseHeader decodes a token header, refusing fields that fetch or embed keys and non-string alg, kid or typ.
func parseHeader(part string) (header, error) {
	b, err := base64.RawURLEncoding.DecodeString(part)
	if err != nil {
		return header{}, err
	}
	var fields map[string]json.RawMessage
	if err := json.Unmarshal(b, &fields); err != nil {
		return header{}, err
	}
	for _, name := range refusedHeaders {
		if _, ok := fields[name]; ok {
			return header{}, fmt.Errorf("header field %q is not accepted", name)
		}
	}
	h := header{fields: len(fields)}
	for name, dst := range map[string]*string{"alg": &h.Alg, "kid": &h.Kid, "typ": &h.Typ} {
		if raw, ok := fields[name]; ok {
			if err := json.Unmarshal(raw, dst); err != nil {
				return header{}, fmt.Errorf("header field %q: %w", name, err)
			}
		}
	}
	return h, nil
}

// verifySignature checks the token against its key: ML-DSA-65 keys only sign plain alg, kid, typ JWT headers.
func verifySignature(key Key, h header, raw string) error {
	if key.Alg != "" && key.Alg != h.Alg {
		return unauthenticated(reasonKeyMismatch, nil)
	}
	if key.pq != nil || h.Alg == AlgMLDSA65 {
		if key.pq == nil || h.Typ != typJWT || h.fields != 3 {
			return unauthenticated(reasonKeyMismatch, nil)
		}
		if err := verifyCompact(key.pq, raw); err != nil {
			return unauthenticated(reasonSignature, err)
		}
		return nil
	}
	alg, ok := jwa.LookupSignatureAlgorithm(h.Alg)
	if !ok || !keyAllows(key.classic, alg) {
		return unauthenticated(reasonKeyMismatch, nil)
	}
	if _, err := jws.Verify([]byte(raw), jws.WithKey(alg, key.classic), jws.WithCompact()); err != nil {
		return unauthenticated(reasonSignature, err)
	}
	return nil
}

// keyAllows reports whether a key may be used to check signatures with the given method.
func keyAllows(key jwk.Key, alg jwa.SignatureAlgorithm) bool {
	if use, ok := key.KeyUsage(); ok && use != jwk.ForSignature.String() {
		return false
	}
	if keyAlg, ok := key.Algorithm(); ok && keyAlg.String() != alg.String() {
		return false
	}
	return true
}

// claimsOf reads the caller details out of a checked token.
func claimsOf(tok jwt.Token, is *issuer) (*Claims, error) {
	sub, _ := tok.Subject()
	if !validSubject(sub) {
		return nil, unauthenticated(reasonSubject, nil)
	}
	aud, _ := tok.Audience()
	c := &Claims{
		Subject:          sub,
		Issuer:           is.Name,
		Audience:         aud,
		Kind:             is.Kind,
		trustAllAccounts: is.Kind == Service && is.TrustAllAccounts,
	}
	if tok.Has(scopeClaim) {
		var scope string
		if err := tok.Get(scopeClaim, &scope); err != nil {
			return nil, unauthenticated(reasonScopes, err)
		}
		c.Scopes = strings.Fields(scope)
		if !validList(c.Scopes) {
			return nil, unauthenticated(reasonScopes, nil)
		}
	}
	if is.Kind != User {
		return c, nil
	}
	var err error
	if c.Wallets, err = listClaim(tok, walletsClaim, reasonWallets); err != nil {
		return nil, err
	}
	if c.Roles, err = listClaim(tok, rolesClaim, reasonRoles); err != nil {
		return nil, err
	}
	return c, nil
}

// listClaim reads and checks an optional list field from a token.
func listClaim(tok jwt.Token, name, reason string) ([]string, error) {
	if !tok.Has(name) {
		return nil, nil
	}
	var items []string
	if err := tok.Get(name, &items); err != nil {
		return nil, unauthenticated(reason, err)
	}
	if !validList(items) {
		return nil, unauthenticated(reason, nil)
	}
	return items, nil
}
