package auth

import (
	"context"
	"crypto"
	"crypto/ecdsa"
	"crypto/ed25519"
	"crypto/elliptic"
	"crypto/hmac"
	"crypto/mldsa"
	"crypto/rand"
	"crypto/rsa"
	"crypto/sha256"
	"crypto/x509"
	"encoding/base64"
	"encoding/json"
	"encoding/pem"
	"errors"
	"fmt"
	"io"
	"math/big"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/gin-gonic/gin"
	"github.com/lestrrat-go/jwx/v3/jwa"
	"github.com/lestrrat-go/jwx/v3/jwk"
	"github.com/lestrrat-go/jwx/v3/jws"
	"github.com/lestrrat-go/jwx/v3/jwt"
	"go.uber.org/goleak"
	"go.uber.org/zap"
	"go.uber.org/zap/zaptest/observer"
	"golang.org/x/time/rate"
)

// TestMain puts gin in test mode and checks that no background goroutines are left after the tests.
func TestMain(m *testing.M) {
	gin.SetMode(gin.TestMode)
	goleak.VerifyTestMain(m)
}

// These are the fixed service names, audience and wallets used across the tests.
const (
	thisService  = "ledger"
	userIssuer   = "https://auth.ultrafinance.test"
	userAudience = "ultrafinance"
	evmWallet    = "0xAbCdEf0123456789abcdef0123456789ABCDEF01"
	solWallet    = "9xQeWvG816bUx9EPjHmaT23yvVM2ZWbrrpZb9PusVFin"
)

// jwksServer is a fake key server whose reply can be changed during a test.
type jwksServer struct {
	mu   sync.Mutex
	body []byte
	code int
	hits atomic.Int64
	url  string
}

// newJWKSServer starts a fake key server that returns the given body and counts its hits.
func newJWKSServer(t *testing.T, body []byte) *jwksServer {
	t.Helper()
	s := &jwksServer{body: body, code: http.StatusOK}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		s.hits.Add(1)
		s.mu.Lock()
		defer s.mu.Unlock()
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(s.code)
		_, _ = w.Write(s.body)
	}))
	t.Cleanup(srv.Close)
	s.url = srv.URL + JWKSPath
	return s
}

// set changes the body the fake key server returns.
func (s *jwksServer) set(body []byte) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.body = body
}

// newSeed makes a random private key seed in base64.
func newSeed(t *testing.T) string {
	t.Helper()
	seed := make([]byte, ed25519.SeedSize)
	if _, err := rand.Read(seed); err != nil {
		t.Fatal(err)
	}
	return base64.StdEncoding.EncodeToString(seed)
}

// newSigner makes a Signer with a fresh random key or fails the test.
func newSigner(t *testing.T, service, kid string, opts ...SignerOption) *Signer {
	t.Helper()
	s, err := NewSigner(service, newSeed(t), kid, opts...)
	if err != nil {
		t.Fatal(err)
	}
	return s
}

// jwksOf returns the Signer's public key document with any extra classical public keys added.
func jwksOf(t *testing.T, s *Signer, extra ...jwk.Key) []byte {
	t.Helper()
	var doc struct {
		Keys []json.RawMessage `json:"keys"`
	}
	if err := json.Unmarshal(s.jwks, &doc); err != nil {
		t.Fatal(err)
	}
	for _, k := range extra {
		pub, err := k.PublicKey()
		if err != nil {
			t.Fatal(err)
		}
		b, err := json.Marshal(pub)
		if err != nil {
			t.Fatal(err)
		}
		doc.Keys = append(doc.Keys, b)
	}
	b, err := json.Marshal(doc)
	if err != nil {
		t.Fatal(err)
	}
	return b
}

// signML makes an ML-DSA-65 token from raw claims under the given header so tests can build bad tokens by hand.
func signML(t *testing.T, key *mldsa.PrivateKey, header map[string]any, claims map[string]any) string {
	t.Helper()
	h, err := json.Marshal(header)
	if err != nil {
		t.Fatal(err)
	}
	payload, err := json.Marshal(claims)
	if err != nil {
		t.Fatal(err)
	}
	b64 := base64.RawURLEncoding.EncodeToString
	input := b64(h) + "." + b64(payload)
	sig, err := key.Sign(nil, []byte(input), &mldsa.Options{})
	if err != nil {
		t.Fatal(err)
	}
	return input + "." + b64(sig)
}

// mlHeader returns the header the Signer writes for kid.
func mlHeader(kid string) map[string]any {
	return map[string]any{"alg": AlgMLDSA65, "kid": kid, "typ": "JWT"}
}

// decodeToken returns the header and claims of a compact token without checking it.
func decodeToken(t *testing.T, raw string) (map[string]any, jwt.Token) {
	t.Helper()
	parts := strings.Split(raw, ".")
	if len(parts) != 3 {
		t.Fatalf("token has %d parts", len(parts))
	}
	h, err := base64.RawURLEncoding.DecodeString(parts[0])
	if err != nil {
		t.Fatal(err)
	}
	var header map[string]any
	if err := json.Unmarshal(h, &header); err != nil {
		t.Fatal(err)
	}
	payload, err := base64.RawURLEncoding.DecodeString(parts[1])
	if err != nil {
		t.Fatal(err)
	}
	tok, err := jwt.Parse(payload, jwt.WithVerify(false), jwt.WithValidate(false), jwt.WithTypedClaim(scopeClaim, ""))
	if err != nil {
		t.Fatal(err)
	}
	return header, tok
}

// newKey makes a fresh private key for the given signing method, with an optional id.
func newKey(t *testing.T, alg jwa.SignatureAlgorithm, kid string) jwk.Key {
	t.Helper()
	var raw any
	if alg == jwa.ES256() {
		k, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
		if err != nil {
			t.Fatal(err)
		}
		raw = k
	} else {
		_, k, err := ed25519.GenerateKey(rand.Reader)
		if err != nil {
			t.Fatal(err)
		}
		raw = k
	}
	key, err := jwk.Import(raw)
	if err != nil {
		t.Fatal(err)
	}
	if kid != "" {
		if err := key.Set(jwk.KeyIDKey, kid); err != nil {
			t.Fatal(err)
		}
	}
	if err := key.Set(jwk.AlgorithmKey, alg); err != nil {
		t.Fatal(err)
	}
	return key
}

// sign makes a signed token from raw claims so tests can build bad tokens by hand.
func sign(t *testing.T, alg jwa.SignatureAlgorithm, key any, claims map[string]any, opts ...jws.WithKeySuboption) string {
	t.Helper()
	payload, err := json.Marshal(claims)
	if err != nil {
		t.Fatal(err)
	}
	signed, err := jws.Sign(payload, jws.WithKey(alg, key, opts...))
	if err != nil {
		t.Fatal(err)
	}
	return string(signed)
}

// userClaims returns a valid set of user token fields.
func userClaims(now time.Time) map[string]any {
	return map[string]any{
		"iss":     userIssuer,
		"sub":     "user-1",
		"aud":     []string{userAudience},
		"iat":     now.Unix(),
		"exp":     now.Add(time.Hour).Unix(),
		"wallets": []string{evmWallet, solWallet},
		"roles":   []string{"trader"},
	}
}

// serviceClaims returns a valid set of router service token fields.
func serviceClaims(now time.Time) map[string]any {
	return map[string]any{
		"iss": "router", "sub": "router", "aud": []string{thisService},
		"iat": now.Unix(), "nbf": now.Unix(), "exp": now.Add(time.Minute).Unix(), "jti": "x",
	}
}

// with returns a copy of the claims with fields changed, or removed when the value is nil.
func with(claims map[string]any, kv ...any) map[string]any {
	out := make(map[string]any, len(claims))
	for k, v := range claims {
		out[k] = v
	}
	for i := 0; i < len(kv); i += 2 {
		k := kv[i].(string)
		if kv[i+1] == nil {
			delete(out, k)
			continue
		}
		out[k] = kv[i+1]
	}
	return out
}

// newFetcher makes a key fetcher with the given refresh wait and closes it after the test.
func newFetcher(t *testing.T, cooldown time.Duration, issuers ...Issuer) *JWKSFetcher {
	t.Helper()
	f, err := NewJWKSFetcher(issuers...)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if err := f.Close(); err != nil {
			t.Error(err)
		}
	})
	for _, is := range f.issuers {
		is.refresh = rate.Sometimes{Interval: cooldown}
	}
	return f
}

// fixture bundles the signers, key servers and verifier shared by many tests.
type fixture struct {
	fetcher  *JWKSFetcher
	verifier *Verifier
	auth     *Signer
	ecKey    jwk.Key
	authJWKS *jwksServer
	router   *Signer
	notifier *Signer
}

// newFixture sets up a user issuer and three service issuers with live fake key servers.
func newFixture(t *testing.T, cooldown time.Duration) *fixture {
	t.Helper()
	fx := &fixture{
		auth:     newSigner(t, "auth", "auth-1", WithUserTokens(userIssuer, 0, userAudience, thisService)),
		ecKey:    newKey(t, jwa.ES256(), "user-ec-1"),
		router:   newSigner(t, "router", "router-1"),
		notifier: newSigner(t, "notifier", "notifier-1"),
	}
	fx.authJWKS = newJWKSServer(t, jwksOf(t, fx.auth, fx.ecKey))
	routerJWKS := newJWKSServer(t, jwksOf(t, fx.router))
	notifierJWKS := newJWKSServer(t, jwksOf(t, fx.notifier))
	fx.fetcher = newFetcher(t, cooldown,
		Issuer{Name: userIssuer, JWKSURL: fx.authJWKS.url, Kind: User},
		Issuer{Name: "auth", JWKSURL: fx.authJWKS.url, Kind: Service},
		Issuer{Name: "router", JWKSURL: routerJWKS.url, Kind: Service, TrustAllAccounts: true},
		Issuer{Name: "notifier", JWKSURL: notifierJWKS.url, Kind: Service},
	)
	if err := fx.fetcher.FetchOnStartup(context.Background()); err != nil {
		t.Fatal(err)
	}
	fx.verifier = NewVerifier(fx.fetcher)
	return fx
}

// reasonOf checks the error is a plain unauthenticated rejection and returns its logged reason.
func reasonOf(t *testing.T, err error) string {
	t.Helper()
	if err == nil {
		t.Fatal("expected an error")
	}
	if !errors.Is(err, ErrUnauthenticated) {
		t.Fatalf("expected ErrUnauthenticated, got %v", err)
	}
	if err.Error() != ErrUnauthenticated.Error() {
		t.Fatalf("error string leaks detail: %q", err.Error())
	}
	var authErr *Error
	if !errors.As(err, &authErr) {
		t.Fatalf("expected *Error, got %T", err)
	}
	return authErr.Reason
}

// TestEndToEnd walks the main flow from publishing keys to a user and a service calling a protected API.
func TestEndToEnd(t *testing.T) {
	t.Parallel()
	issuer := newSigner(t, "auth", "auth-1", WithUserTokens(userIssuer, 0, userAudience, thisService))
	router := newSigner(t, "router", "router-1")
	issuerKeys := httptest.NewServer(issuer.JWKSHandler())
	t.Cleanup(issuerKeys.Close)
	routerKeys := httptest.NewServer(router.JWKSHandler())
	t.Cleanup(routerKeys.Close)

	fetcher := newFetcher(t, time.Second,
		Issuer{Name: userIssuer, JWKSURL: issuerKeys.URL + JWKSPath, Kind: User},
		Issuer{Name: "router", JWKSURL: routerKeys.URL + JWKSPath, Kind: Service},
	)
	if err := fetcher.FetchOnStartup(context.Background()); err != nil {
		t.Fatalf("fetch on startup: %v", err)
	}
	verifier := NewVerifier(fetcher)

	r := gin.New()
	r.GET("/wallets/:account", RequireUserRole(verifier, thisService, "trader"), func(c *gin.Context) {
		claims, _ := ClaimsFrom(c)
		if !claims.CanActOn(c.Param("account")) {
			c.Status(http.StatusForbidden)
			return
		}
		c.String(http.StatusOK, claims.Subject)
	})
	r.POST("/ledger", RequireServiceJWT(verifier, thisService, ""), func(c *gin.Context) {
		claims, _ := ClaimsFrom(c)
		c.String(http.StatusOK, claims.Subject)
	})
	r.POST("/scoped", RequireServiceJWT(verifier, thisService, "ledger:write"), func(c *gin.Context) {
		c.String(http.StatusOK, "scoped")
	})
	api := httptest.NewServer(r)
	t.Cleanup(api.Close)

	userGet := func(t *testing.T, token, account string) (int, string) {
		t.Helper()
		req, err := http.NewRequestWithContext(t.Context(), http.MethodGet, api.URL+"/wallets/"+account, nil)
		if err != nil {
			t.Fatal(err)
		}
		req.Header.Set("Authorization", "Bearer "+token)
		resp, err := api.Client().Do(req)
		if err != nil {
			t.Fatal(err)
		}
		defer func() { _ = resp.Body.Close() }()
		body, err := io.ReadAll(resp.Body)
		if err != nil {
			t.Fatal(err)
		}
		return resp.StatusCode, string(body)
	}

	trader, err := issuer.UserToken("user-1", []string{evmWallet}, "trader")
	if err != nil {
		t.Fatal(err)
	}

	t.Run("user acts on own wallet", func(t *testing.T) {
		if code, body := userGet(t, trader, strings.ToLower(evmWallet)); code != http.StatusOK || body != "user-1" {
			t.Fatalf("status = %d body = %q", code, body)
		}
	})

	t.Run("user refused on another wallet", func(t *testing.T) {
		if code, _ := userGet(t, trader, solWallet); code != http.StatusForbidden {
			t.Fatalf("status = %d, expected %d", code, http.StatusForbidden)
		}
	})

	t.Run("user without role refused", func(t *testing.T) {
		plain, err := issuer.UserToken("user-2", []string{evmWallet})
		if err != nil {
			t.Fatal(err)
		}
		if code, _ := userGet(t, plain, evmWallet); code != http.StatusForbidden {
			t.Fatalf("status = %d, expected %d", code, http.StatusForbidden)
		}
	})

	t.Run("token from unpublished key refused", func(t *testing.T) {
		forger := newSigner(t, "auth", "auth-1", WithUserTokens(userIssuer, 0, userAudience, thisService))
		forged, err := forger.UserToken("user-1", []string{evmWallet}, "trader")
		if err != nil {
			t.Fatal(err)
		}
		if code, _ := userGet(t, forged, evmWallet); code != http.StatusUnauthorized {
			t.Fatalf("status = %d, expected %d", code, http.StatusUnauthorized)
		}
	})

	t.Run("service writes through transport", func(t *testing.T) {
		client := &http.Client{Transport: Transport(router, thisService, api.Client().Transport)}
		req, err := http.NewRequestWithContext(t.Context(), http.MethodPost, api.URL+"/ledger", strings.NewReader(`{"amount":"1"}`))
		if err != nil {
			t.Fatal(err)
		}
		resp, err := client.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		defer func() { _ = resp.Body.Close() }()
		body, err := io.ReadAll(resp.Body)
		if err != nil {
			t.Fatal(err)
		}
		if resp.StatusCode != http.StatusOK || string(body) != "router" {
			t.Fatalf("status = %d body = %q", resp.StatusCode, body)
		}
	})

	t.Run("transport carries the scopes it was given", func(t *testing.T) {
		post := func(scopes ...string) int {
			client := &http.Client{Transport: Transport(router, thisService, api.Client().Transport, scopes...)}
			req, err := http.NewRequestWithContext(t.Context(), http.MethodPost, api.URL+"/scoped", nil)
			if err != nil {
				t.Fatal(err)
			}
			resp, err := client.Do(req)
			if err != nil {
				t.Fatal(err)
			}
			_ = resp.Body.Close()
			return resp.StatusCode
		}
		if code := post(); code != http.StatusForbidden {
			t.Fatalf("without the scope: status = %d, expected %d", code, http.StatusForbidden)
		}
		if code := post("ledger:write"); code != http.StatusOK {
			t.Fatalf("with the scope: status = %d, expected %d", code, http.StatusOK)
		}
	})
}

// TestVerify checks good tokens are accepted with the right details and bad or forged tokens are refused.
func TestVerify(t *testing.T) {
	t.Run("user token from signer", func(t *testing.T) {
		t.Parallel()
		fx := newFixture(t, time.Second)
		raw, err := fx.auth.UserToken("user-1", []string{evmWallet, solWallet}, "trader", "admin")
		if err != nil {
			t.Fatal(err)
		}
		c, err := fx.verifier.Verify(context.Background(), raw)
		if err != nil {
			t.Fatalf("verify: %v", err)
		}
		if c.Kind != User || c.Subject != "user-1" || c.Issuer != userIssuer ||
			!slices.Equal(c.Audience, []string{userAudience, thisService}) ||
			!slices.Equal(c.Wallets, []string{evmWallet, solWallet}) ||
			!slices.Equal(c.Roles, []string{"trader", "admin"}) || len(c.Scopes) != 0 {
			t.Fatalf("unexpected claims %+v", c)
		}
		if !c.HasRole("admin") || c.HasRole("root") || !c.CanActOn(solWallet) {
			t.Fatalf("unexpected claim helpers for %+v", c)
		}
	})

	t.Run("user token es256", func(t *testing.T) {
		t.Parallel()
		fx := newFixture(t, time.Second)
		c, err := fx.verifier.Verify(context.Background(), sign(t, jwa.ES256(), fx.ecKey, userClaims(time.Now())))
		if err != nil {
			t.Fatalf("verify: %v", err)
		}
		if c.Kind != User || c.Subject != "user-1" {
			t.Fatalf("unexpected claims %+v", c)
		}
	})

	t.Run("service token", func(t *testing.T) {
		t.Parallel()
		fx := newFixture(t, time.Second)
		raw, err := fx.router.ServiceTokenWithScopes(thisService, "ledger:write", "ledger:read")
		if err != nil {
			t.Fatal(err)
		}
		c, err := fx.verifier.Verify(context.Background(), raw)
		if err != nil {
			t.Fatalf("verify: %v", err)
		}
		if c.Kind != Service || c.Subject != "router" || c.Issuer != "router" || !slices.Equal(c.Audience, []string{thisService}) {
			t.Fatalf("unexpected claims %+v", c)
		}
		if !c.HasScope("ledger:write") || !c.HasScope("ledger:read") || c.HasScope("ledger:admin") || c.HasRole("trader") {
			t.Fatalf("unexpected scopes %v", c.Scopes)
		}
		if !c.CanActOn(solWallet) || c.Wallets != nil {
			t.Fatalf("trusted service should act on any account: %+v", c)
		}
	})

	t.Run("rejects", func(t *testing.T) {
		t.Parallel()
		fx := newFixture(t, time.Hour)
		now := time.Now()
		rawPub := fx.auth.key.PublicKey().Bytes()
		edKey := newKey(t, jwa.EdDSA(), "router-1")
		hsHeaders := jws.NewHeaders()
		if err := hsHeaders.Set(jws.KeyIDKey, "auth-1"); err != nil {
			t.Fatal(err)
		}
		routerToken, err := fx.router.ServiceToken(thisService)
		if err != nil {
			t.Fatal(err)
		}
		b64 := base64.RawURLEncoding.EncodeToString
		user := func(claims map[string]any) string { return signML(t, fx.auth.key, mlHeader("auth-1"), claims) }
		router := func(claims map[string]any) string { return signML(t, fx.router.key, mlHeader("router-1"), claims) }
		routerWith := func(kv ...any) string {
			return signML(t, fx.router.key, with(mlHeader("router-1"), kv...), serviceClaims(now))
		}

		tests := []struct {
			name   string
			token  func(t *testing.T) string
			reason string
		}{
			{name: "empty", token: func(*testing.T) string { return "" }, reason: reasonMissingToken},
			{name: "garbage", token: func(*testing.T) string { return "not-a-jwt" }, reason: reasonMalformed},
			{name: "wrong issuer", reason: reasonUnknownIssuer, token: func(t *testing.T) string {
				return user(with(userClaims(now), "iss", "https://evil.test"))
			}},
			{name: "unknown kid", reason: reasonUnknownKey, token: func(t *testing.T) string {
				return sign(t, jwa.EdDSA(), newKey(t, jwa.EdDSA(), "never-published"), userClaims(now))
			}},
			{name: "missing kid", reason: reasonMissingKeyID, token: func(t *testing.T) string {
				return sign(t, jwa.EdDSA(), newKey(t, jwa.EdDSA(), ""), userClaims(now))
			}},
			{name: "expired", reason: reasonClaims, token: func(t *testing.T) string {
				return user(with(userClaims(now), "iat", now.Add(-2*time.Hour).Unix(), "exp", now.Add(-time.Hour).Unix()))
			}},
			{name: "nbf in future", reason: reasonClaims, token: func(t *testing.T) string {
				return user(with(userClaims(now), "nbf", now.Add(10*time.Minute).Unix()))
			}},
			{name: "iat in future", reason: reasonClaims, token: func(t *testing.T) string {
				return user(with(userClaims(now), "iat", now.Add(10*time.Minute).Unix()))
			}},
			{name: "missing audience", reason: reasonClaims, token: func(t *testing.T) string {
				return user(with(userClaims(now), "aud", nil))
			}},
			{name: "missing exp", reason: reasonClaims, token: func(t *testing.T) string {
				return user(with(userClaims(now), "exp", nil))
			}},
			{name: "alg none", reason: reasonAlgorithm, token: func(*testing.T) string {
				header, _ := json.Marshal(map[string]string{"alg": "none", "kid": "auth-1", "typ": "JWT"})
				payload, _ := json.Marshal(userClaims(now))
				return b64(header) + "." + b64(payload) + "."
			}},
			{name: "hs256 with public key as secret", reason: reasonAlgorithm, token: func(t *testing.T) string {
				return sign(t, jwa.HS256(), []byte(rawPub), userClaims(now), jws.WithProtectedHeaders(hsHeaders))
			}},
			{name: "es256 for service issuer", reason: reasonAlgorithm, token: func(t *testing.T) string {
				return sign(t, jwa.ES256(), fx.ecKey, serviceClaims(now))
			}},
			{name: "user issuer key claiming router issuer", reason: reasonUnknownKey, token: func(t *testing.T) string {
				return user(serviceClaims(now))
			}},
			{name: "notifier key claiming router issuer", reason: reasonUnknownKey, token: func(t *testing.T) string {
				return signML(t, fx.notifier.key, mlHeader("notifier-1"), serviceClaims(now))
			}},
			{name: "router key claiming user issuer", reason: reasonUnknownKey, token: func(t *testing.T) string {
				return router(userClaims(now))
			}},
			{name: "tampered payload", reason: reasonSignature, token: func(*testing.T) string {
				parts := strings.Split(routerToken, ".")
				payload, _ := json.Marshal(with(serviceClaims(now), "scope", "ledger:admin"))
				return parts[0] + "." + b64(payload) + "." + parts[2]
			}},
			{name: "oversize token", reason: reasonTokenTooLarge, token: func(t *testing.T) string {
				return user(with(userClaims(now), "pad", strings.Repeat("a", maxTokenSize)))
			}},
			{name: "user lifetime too long", reason: reasonClaims, token: func(t *testing.T) string {
				return user(with(userClaims(now), "exp", now.Add(48*time.Hour).Unix()))
			}},
			{name: "service lifetime too long", reason: reasonClaims, token: func(t *testing.T) string {
				return router(with(serviceClaims(now), "exp", now.Add(10*time.Minute).Unix()))
			}},
			{name: "service subject differs from issuer", reason: reasonClaims, token: func(t *testing.T) string {
				return router(with(serviceClaims(now), "sub", "admin"))
			}},
			{name: "service token without nbf", reason: reasonClaims, token: func(t *testing.T) string {
				return router(with(serviceClaims(now), "nbf", nil))
			}},
			{name: "user without subject", reason: reasonClaims, token: func(t *testing.T) string {
				return user(with(userClaims(now), "sub", nil))
			}},
			{name: "user with empty subject", reason: reasonSubject, token: func(t *testing.T) string {
				return user(with(userClaims(now), "sub", ""))
			}},
			{name: "empty wallet", reason: reasonWallets, token: func(t *testing.T) string {
				return user(with(userClaims(now), "wallets", []string{"0xabc", ""}))
			}},
			{name: "too many wallets", reason: reasonWallets, token: func(t *testing.T) string {
				return user(with(userClaims(now), "wallets", slices.Repeat([]string{"w"}, maxListItems+1)))
			}},
			{name: "non string wallet", reason: reasonMalformed, token: func(t *testing.T) string {
				return user(with(userClaims(now), "wallets", []any{"0xabc", 7}))
			}},
			{name: "role with whitespace", reason: reasonRoles, token: func(t *testing.T) string {
				return user(with(userClaims(now), "roles", []string{"super admin"}))
			}},
			{name: "scope not a string", reason: reasonMalformed, token: func(t *testing.T) string {
				return router(with(serviceClaims(now), "scope", []string{"a"}))
			}},
			{name: "eddsa for service issuer", reason: reasonAlgorithm, token: func(t *testing.T) string {
				return sign(t, jwa.EdDSA(), edKey, serviceClaims(now))
			}},
			{name: "ml-dsa token relabelled eddsa", reason: reasonKeyMismatch, token: func(t *testing.T) string {
				return signML(t, fx.auth.key, with(mlHeader("auth-1"), "alg", "EdDSA"), userClaims(now))
			}},
			{name: "classical key claiming ml-dsa", reason: reasonKeyMismatch, token: func(t *testing.T) string {
				return signML(t, fx.router.key, mlHeader("user-ec-1"), userClaims(now))
			}},
			{name: "ml-dsa header without typ", reason: reasonKeyMismatch, token: func(*testing.T) string {
				return routerWith("typ", nil)
			}},
			{name: "ml-dsa header with extra field", reason: reasonKeyMismatch, token: func(*testing.T) string {
				return routerWith("cty", "JWT")
			}},
			{name: "header naming its own key url", reason: reasonMalformed, token: func(*testing.T) string {
				return routerWith("jku", "https://evil.test/jwks.json")
			}},
			{name: "header embedding its own key", reason: reasonMalformed, token: func(*testing.T) string {
				return routerWith("jwk", map[string]any{"kty": "AKP"})
			}},
			{name: "tampered signature", reason: reasonSignature, token: func(*testing.T) string {
				parts := strings.Split(routerToken, ".")
				sig, _ := base64.RawURLEncoding.DecodeString(parts[2])
				sig[0] ^= 0xff
				return parts[0] + "." + parts[1] + "." + b64(sig)
			}},
			{name: "signature from another ml-dsa key", reason: reasonSignature, token: func(*testing.T) string {
				return signML(t, fx.notifier.key, mlHeader("router-1"), serviceClaims(now))
			}},
		}
		for _, tt := range tests {
			t.Run(tt.name, func(t *testing.T) {
				_, err := fx.verifier.Verify(context.Background(), tt.token(t))
				if got := reasonOf(t, err); got != tt.reason {
					var authErr *Error
					errors.As(err, &authErr)
					t.Fatalf("reason = %q, expected %q (cause: %v)", got, tt.reason, authErr.Err)
				}
			})
		}
	})

	t.Run("refreshes on rotation", func(t *testing.T) {
		t.Parallel()
		old := newSigner(t, "router", "router-1")
		srv := newJWKSServer(t, jwksOf(t, old))
		f := newFetcher(t, time.Nanosecond, Issuer{Name: "router", JWKSURL: srv.url, Kind: Service})
		v := NewVerifier(f)
		oldToken, err := old.ServiceToken(thisService)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := v.Verify(context.Background(), oldToken); err != nil {
			t.Fatalf("old token: %v", err)
		}

		rotated := newSigner(t, "router", "router-2", WithPublicKey("router-1", old.key.PublicKey()))
		srv.set(jwksOf(t, rotated))
		newToken, err := rotated.ServiceToken(thisService)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := v.Verify(context.Background(), newToken); err != nil {
			t.Fatalf("rotated token after unknown kid refresh: %v", err)
		}
		if _, err := v.Verify(context.Background(), oldToken); err != nil {
			t.Fatalf("previous key should still verify during rotation: %v", err)
		}

		retired := newSigner(t, "router", "router-3")
		srv.set(jwksOf(t, retired))
		retiredToken, err := retired.ServiceToken(thisService)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := v.Verify(context.Background(), retiredToken); err != nil {
			t.Fatalf("token after second rotation: %v", err)
		}
		_, err = v.Verify(context.Background(), oldToken)
		if got := reasonOf(t, err); got != reasonUnknownKey {
			t.Fatalf("retired key reason = %q", got)
		}
	})

	t.Run("refresh is rate limited", func(t *testing.T) {
		t.Parallel()
		fx := newFixture(t, time.Hour)
		before := fx.authJWKS.hits.Load()
		for i := range 5 {
			raw := sign(t, jwa.EdDSA(), newKey(t, jwa.EdDSA(), "unknown-"+string(rune('a'+i))), userClaims(time.Now()))
			if _, err := fx.verifier.Verify(context.Background(), raw); !errors.Is(err, ErrUnauthenticated) {
				t.Fatalf("expected rejection, got %v", err)
			}
		}
		if extra := fx.authJWKS.hits.Load() - before; extra > 1 {
			t.Fatalf("expected at most one refresh, got %d fetches", extra)
		}
	})
}

// TestFetcher checks key downloads, per-issuer key lookup and refusal of unsafe issuer setups.
func TestFetcher(t *testing.T) {
	t.Run("upstreams", func(t *testing.T) {
		t.Parallel()
		f, err := NewJWKSFetcher(Issuer{Name: "router", JWKSURL: "https://router.test/jwks.json", Kind: Service})
		if err != nil {
			t.Fatal(err)
		}
		if got := f.Upstreams(); len(got) != 1 || got["jwks router"] != "https://router.test/jwks.json" {
			t.Fatalf("upstreams = %v", got)
		}
	})

	t.Run("fetch on startup", func(t *testing.T) {
		t.Parallel()
		good := newJWKSServer(t, jwksOf(t, newSigner(t, "router", "router-1")))
		bad := newJWKSServer(t, []byte(`{"error":"down"}`))
		bad.code = http.StatusServiceUnavailable

		ok := newFetcher(t, time.Second, Issuer{Name: "router", JWKSURL: good.url, Kind: Service})
		if err := ok.FetchOnStartup(context.Background()); err != nil {
			t.Fatalf("expected startup fetch to succeed: %v", err)
		}
		services := newFetcher(t, time.Second,
			Issuer{Name: "router", JWKSURL: good.url, Kind: Service},
			Issuer{Name: "notifier", JWKSURL: bad.url, Kind: Service},
		)
		err := services.FetchOnStartup(context.Background())
		if pending := services.Pending(); err != nil || len(pending) != 1 || pending[0] != bad.url {
			t.Fatalf("expected the down service issuer to be pending, got %v, %v", pending, err)
		}
		users := newFetcher(t, time.Second,
			Issuer{Name: "router", JWKSURL: good.url, Kind: Service},
			Issuer{Name: "people", JWKSURL: bad.url, Kind: User},
		)
		if err := users.FetchOnStartup(context.Background()); err == nil {
			t.Fatal("expected startup fetch to fail when a user issuer is down")
		}
	})

	t.Run("get key", func(t *testing.T) {
		t.Parallel()
		fx := newFixture(t, time.Second)
		key, err := fx.fetcher.GetKey(context.Background(), "router", "router-1")
		if err != nil {
			t.Fatal(err)
		}
		if key.ID != "router-1" || key.Alg != AlgMLDSA65 {
			t.Fatalf("key = %+v", key)
		}
		if _, err := fx.fetcher.GetKey(context.Background(), "evil", "router-1"); err == nil {
			t.Fatal("expected unknown issuer error")
		}
		if _, err := fx.fetcher.GetKey(context.Background(), "notifier", "router-1"); err == nil {
			t.Fatal("expected key from another issuer to be unavailable")
		}
	})

	t.Run("rejects config", func(t *testing.T) {
		t.Parallel()
		ok := "http://127.0.0.1:1/jwks.json"
		tests := []struct {
			name    string
			issuers []Issuer
		}{
			{name: "no issuers"},
			{name: "http on non local host", issuers: []Issuer{{Name: "a", JWKSURL: "http://auth.example.com/jwks.json", Kind: User}}},
			{name: "http on lookalike host", issuers: []Issuer{{Name: "a", JWKSURL: "http://localhost.evil.com/jwks.json", Kind: User}}},
			{name: "credentials in url", issuers: []Issuer{{Name: "a", JWKSURL: "https://u:p@auth.example.com/jwks.json", Kind: User}}},
			{name: "ftp scheme", issuers: []Issuer{{Name: "a", JWKSURL: "ftp://auth.example.com/jwks.json", Kind: User}}},
			{name: "missing kind", issuers: []Issuer{{Name: "a", JWKSURL: ok}}},
			{name: "missing name", issuers: []Issuer{{JWKSURL: ok, Kind: User}}},
			{name: "duplicate name", issuers: []Issuer{{Name: "a", JWKSURL: ok, Kind: User}, {Name: "a", JWKSURL: ok, Kind: Service}}},
			{name: "hs256 allowed", issuers: []Issuer{{Name: "a", JWKSURL: ok, Kind: User, AllowedAlgs: []string{"HS256"}}}},
			{name: "none allowed", issuers: []Issuer{{Name: "a", JWKSURL: ok, Kind: User, AllowedAlgs: []string{"none"}}}},
			{name: "unknown alg", issuers: []Issuer{{Name: "a", JWKSURL: ok, Kind: User, AllowedAlgs: []string{"XX1"}}}},
			{name: "es256 for service", issuers: []Issuer{{Name: "a", JWKSURL: ok, Kind: Service, AllowedAlgs: []string{"ES256"}}}},
			{name: "eddsa for service", issuers: []Issuer{{Name: "a", JWKSURL: ok, Kind: Service, AllowedAlgs: []string{"EdDSA"}}}},
			{name: "service lifetime too long", issuers: []Issuer{{Name: "a", JWKSURL: ok, Kind: Service, MaxLifetime: 10 * time.Minute}}},
			{name: "audience on service issuer", issuers: []Issuer{{Name: "a", JWKSURL: ok, Kind: Service, Audience: "x"}}},
			{name: "trust all accounts on user issuer", issuers: []Issuer{{Name: "a", JWKSURL: ok, Kind: User, TrustAllAccounts: true}}},
		}
		for _, tt := range tests {
			t.Run(tt.name, func(t *testing.T) {
				f, err := NewJWKSFetcher(tt.issuers...)
				if err == nil {
					_ = f.Close()
					t.Fatal("expected config error")
				}
			})
		}
		for _, u := range []string{"http://localhost:1/jwks.json", ok, "https://auth.example.com/jwks.json"} {
			if err := checkJWKSURL(u); err != nil {
				t.Fatalf("%s: %v", u, err)
			}
		}
	})
}

// TestAccess checks who may reach each route and act on each wallet, and that refusals never log the token.
func TestAccess(t *testing.T) {
	t.Run("claims can act on", func(t *testing.T) {
		t.Parallel()
		user := &Claims{Kind: User, Subject: "u", Wallets: []string{evmWallet, solWallet}}
		tests := []struct {
			name     string
			claims   *Claims
			account  string
			expected bool
		}{
			{name: "user exact evm", claims: user, account: evmWallet, expected: true},
			{name: "user evm lowercase", claims: user, account: strings.ToLower(evmWallet), expected: true},
			{name: "user evm uppercase hex", claims: user, account: "0x" + strings.ToUpper(evmWallet[2:]), expected: true},
			{name: "user evm uppercase prefix is not evm", claims: user, account: "0X" + evmWallet[2:], expected: false},
			{name: "user exact base58", claims: user, account: solWallet, expected: true},
			{name: "user base58 lowercase", claims: user, account: strings.ToLower(solWallet), expected: false},
			{name: "user other account", claims: user, account: "0x0000000000000000000000000000000000000001", expected: false},
			{name: "user empty account", claims: user, account: "", expected: false},
			{name: "user no wallets", claims: &Claims{Kind: User}, account: evmWallet, expected: false},
			{name: "trusted service", claims: &Claims{Kind: Service, trustAllAccounts: true}, account: solWallet, expected: true},
			{name: "untrusted service", claims: &Claims{Kind: Service}, account: solWallet, expected: false},
			{name: "untrusted service with wallets", claims: &Claims{Kind: Service, Wallets: []string{solWallet}}, account: solWallet, expected: false},
			{name: "unknown kind", claims: &Claims{trustAllAccounts: true, Wallets: []string{solWallet}}, account: solWallet, expected: false},
		}
		for _, tt := range tests {
			t.Run(tt.name, func(t *testing.T) {
				t.Parallel()
				if got := tt.claims.CanActOn(tt.account); got != tt.expected {
					t.Fatalf("CanActOn = %v, expected %v", got, tt.expected)
				}
			})
		}
	})

	t.Run("guards", func(t *testing.T) {
		t.Parallel()
		fx := newFixture(t, time.Second)
		v := fx.verifier
		mustToken := func(raw string, err error) string {
			if err != nil {
				t.Fatal(err)
			}
			return raw
		}
		trader := mustToken(fx.auth.UserToken("user-1", []string{solWallet}, "trader"))
		plainUser := mustToken(fx.auth.UserToken("user-2", nil))
		scoped := mustToken(fx.router.ServiceTokenWithScopes(thisService, "ledger:write"))
		unscoped := mustToken(fx.notifier.ServiceToken(thisService))
		otherAud := mustToken(fx.router.ServiceToken("payments"))

		r := gin.New()
		handler := func(c *gin.Context) {
			claims, ok := ClaimsFrom(c)
			if !ok {
				c.String(http.StatusOK, "anonymous")
				return
			}
			c.String(http.StatusOK, claims.Kind.String()+":"+claims.Subject)
		}
		r.GET("/service", RequireServiceJWT(v, thisService, "ledger:write"), handler)
		r.GET("/service-any-scope", RequireServiceJWT(v, thisService, ""), handler)
		r.GET("/user", RequireUserJWT(v, thisService), handler)
		r.GET("/trader", RequireUserRole(v, thisService, "trader"), handler)
		r.GET("/optional", OptionalUserJWT(v, thisService), handler)
		r.GET("/any", RequireAnyJWT(v, thisService), handler)

		tests := []struct {
			name     string
			path     string
			header   string
			expected int
			body     string
		}{
			{name: "service with scope", path: "/service", header: "Bearer " + scoped, expected: http.StatusOK, body: "service:router"},
			{name: "service missing scope", path: "/service", header: "Bearer " + unscoped, expected: http.StatusForbidden},
			{name: "service guard rejects user", path: "/service", header: "Bearer " + trader, expected: http.StatusForbidden},
			{name: "service without scope requirement", path: "/service-any-scope", header: "Bearer " + unscoped, expected: http.StatusOK, body: "service:notifier"},
			{name: "service wrong audience", path: "/service", header: "Bearer " + otherAud, expected: http.StatusUnauthorized},
			{name: "service missing token", path: "/service", expected: http.StatusUnauthorized},
			{name: "user ok", path: "/user", header: "Bearer " + plainUser, expected: http.StatusOK, body: "user:user-2"},
			{name: "user guard rejects service", path: "/user", header: "Bearer " + scoped, expected: http.StatusForbidden},
			{name: "user invalid token", path: "/user", header: "Bearer a.b.c", expected: http.StatusUnauthorized},
			{name: "user basic scheme", path: "/user", header: "Basic dXNlcjpwYXNz", expected: http.StatusUnauthorized},
			{name: "role present", path: "/trader", header: "Bearer " + trader, expected: http.StatusOK, body: "user:user-1"},
			{name: "role missing", path: "/trader", header: "Bearer " + plainUser, expected: http.StatusForbidden},
			{name: "optional without token", path: "/optional", expected: http.StatusOK, body: "anonymous"},
			{name: "optional with user", path: "/optional", header: "Bearer " + plainUser, expected: http.StatusOK, body: "user:user-2"},
			{name: "optional with invalid token", path: "/optional", header: "Bearer a.b.c", expected: http.StatusUnauthorized},
			{name: "optional with service", path: "/optional", header: "Bearer " + scoped, expected: http.StatusForbidden},
			{name: "any with user", path: "/any", header: "Bearer " + plainUser, expected: http.StatusOK, body: "user:user-2"},
			{name: "any with service", path: "/any", header: "Bearer " + unscoped, expected: http.StatusOK, body: "service:notifier"},
			{name: "any without token", path: "/any", expected: http.StatusUnauthorized},
		}
		for _, tt := range tests {
			t.Run(tt.name, func(t *testing.T) {
				req := httptest.NewRequest(http.MethodGet, tt.path, nil)
				if tt.header != "" {
					req.Header.Set("Authorization", tt.header)
				}
				rec := httptest.NewRecorder()
				r.ServeHTTP(rec, req)
				if rec.Code != tt.expected {
					t.Fatalf("status = %d, expected %d (body %q)", rec.Code, tt.expected, rec.Body.String())
				}
				switch tt.expected {
				case http.StatusUnauthorized:
					if rec.Header().Get("WWW-Authenticate") != "Bearer" || rec.Body.String() != `{"error":"unauthorized"}` {
						t.Fatalf("unexpected 401 response: %q %q", rec.Header().Get("WWW-Authenticate"), rec.Body.String())
					}
				case http.StatusForbidden:
					if rec.Body.String() != `{"error":"forbidden"}` {
						t.Fatalf("unexpected 403 body %q", rec.Body.String())
					}
				default:
					if rec.Body.String() != tt.body {
						t.Fatalf("body = %q, expected %q", rec.Body.String(), tt.body)
					}
				}
			})
		}
	})

	t.Run("extract bearer", func(t *testing.T) {
		t.Parallel()
		tests := []struct {
			name     string
			headers  []string
			expected string
			isFound  bool
		}{
			{name: "none"},
			{name: "bearer", headers: []string{"Bearer abc"}, expected: "abc", isFound: true},
			{name: "lowercase scheme", headers: []string{"bearer abc"}, expected: "abc", isFound: true},
			{name: "basic", headers: []string{"Basic abc"}},
			{name: "empty token", headers: []string{"Bearer "}},
			{name: "token with space", headers: []string{"Bearer a b"}},
			{name: "duplicate headers", headers: []string{"Bearer abc", "Bearer abc"}},
		}
		for _, tt := range tests {
			t.Run(tt.name, func(t *testing.T) {
				t.Parallel()
				req := httptest.NewRequest(http.MethodGet, "/", nil)
				for _, h := range tt.headers {
					req.Header.Add("Authorization", h)
				}
				got, ok := ExtractBearer(req)
				if got != tt.expected || ok != tt.isFound {
					t.Fatalf("ExtractBearer = %q, %v", got, ok)
				}
			})
		}
	})

	t.Run("transport", func(t *testing.T) {
		t.Parallel()
		fx := newFixture(t, time.Second)
		r := gin.New()
		r.GET("/", RequireServiceJWT(fx.verifier, thisService, ""), func(c *gin.Context) {
			claims, _ := ClaimsFrom(c)
			c.String(http.StatusOK, claims.Subject)
		})
		upstream := httptest.NewServer(r)
		t.Cleanup(upstream.Close)

		tests := []struct {
			name     string
			audience string
			expected int
		}{
			{name: "matching audience", audience: thisService, expected: http.StatusOK},
			{name: "other audience", audience: "payments", expected: http.StatusUnauthorized},
		}
		for _, tt := range tests {
			t.Run(tt.name, func(t *testing.T) {
				client := &http.Client{Transport: Transport(fx.router, tt.audience, nil)}
				resp, err := client.Get(upstream.URL)
				if err != nil {
					t.Fatal(err)
				}
				defer func() { _ = resp.Body.Close() }()
				if resp.StatusCode != tt.expected {
					t.Fatalf("status = %d, expected %d", resp.StatusCode, tt.expected)
				}
			})
		}
		if _, err := (&http.Client{Transport: Transport(fx.router, "", nil)}).Get(upstream.URL); err == nil {
			t.Fatal("expected error for empty audience")
		}
	})

	t.Run("reject logs without token", func(t *testing.T) {
		t.Parallel()
		fx := newFixture(t, time.Hour)
		core, logs := observer.New(zap.InfoLevel)
		v := NewVerifier(fx.fetcher, WithLogger(zap.New(core)))
		r := gin.New()
		r.GET("/", RequireAnyJWT(v, thisService), func(c *gin.Context) { c.Status(http.StatusOK) })

		secretPayload := base64.RawURLEncoding.EncodeToString([]byte(`{"sub":"SECRETSUBJECT"}`))
		tokens := []string{
			"eyJhbGciOiJFZERTQSIsImtpZCI6IlNFQ1JFVEtJRCJ9." + secretPayload + ".SECRETSIG",
			"SECRETGARBAGE." + secretPayload + ".x",
			sign(t, jwa.EdDSA(), newKey(t, jwa.EdDSA(), "SECRETKID"), with(userClaims(time.Now()), "sub", "SECRETSUBJECT")),
		}
		for _, token := range tokens {
			req := httptest.NewRequest(http.MethodGet, "/", nil)
			req.Header.Set("Authorization", "Bearer "+token)
			rec := httptest.NewRecorder()
			r.ServeHTTP(rec, req)
			if rec.Code != http.StatusUnauthorized {
				t.Fatalf("status = %d", rec.Code)
			}
		}
		entries := logs.All()
		if len(entries) != len(tokens) {
			t.Fatalf("expected %d log entries, got %d", len(tokens), len(entries))
		}
		for _, e := range entries {
			dump, err := json.Marshal(e.ContextMap())
			if err != nil {
				t.Fatal(err)
			}
			text := e.Message + string(dump)
			for _, token := range tokens {
				if strings.Contains(text, token) {
					t.Fatalf("log entry contains the raw token: %s", text)
				}
			}
			if strings.Contains(text, secretPayload) || strings.Contains(text, "SECRETSIG") || strings.Contains(text, "Bearer") {
				t.Fatalf("log entry leaks token material: %s", text)
			}
			if e.ContextMap()["reason"] == "" {
				t.Fatalf("log entry missing reason: %s", text)
			}
		}

		quiet := NewVerifier(fx.fetcher, WithLogger(nil))
		if quiet.logger == nil {
			t.Fatal("nil logger should become a no-op logger")
		}
	})
}

// TestSigner checks tokens are made, cached and published correctly and bad keys or setups are refused.
func TestSigner(t *testing.T) {
	t.Run("service token cache", func(t *testing.T) {
		t.Parallel()
		s := newSigner(t, "router", "router-1")
		now := time.Now()
		s.now = func() time.Time { return now }

		first, err := s.ServiceToken(thisService)
		if err != nil {
			t.Fatal(err)
		}
		again, err := s.ServiceToken(thisService)
		if err != nil || again != first {
			t.Fatalf("expected cached token, err=%v", err)
		}
		other, err := s.ServiceToken("payments")
		if err != nil || other == first {
			t.Fatalf("expected distinct token per audience, err=%v", err)
		}
		scopedA, err := s.ServiceTokenWithScopes(thisService, "b", "a")
		if err != nil || scopedA == first {
			t.Fatalf("expected distinct token per scope set, err=%v", err)
		}
		scopedB, err := s.ServiceTokenWithScopes(thisService, "a", "b", "a")
		if err != nil || scopedB != scopedA {
			t.Fatalf("expected scope order and duplicates to share a cached token, err=%v", err)
		}
		now = now.Add(serviceTokenTTL - tokenRefreshMargin + time.Second)
		renewed, err := s.ServiceToken(thisService)
		if err != nil || renewed == first {
			t.Fatalf("expected renewed token near expiry, err=%v", err)
		}
		if _, err := s.ServiceToken(""); err == nil {
			t.Fatal("expected error for empty audience")
		}
		if _, err := s.ServiceTokenWithScopes(thisService, "bad scope"); err == nil {
			t.Fatal("expected error for scope with whitespace")
		}

		header, tok := decodeToken(t, scopedA)
		iat, _ := tok.IssuedAt()
		nbf, _ := tok.NotBefore()
		exp, _ := tok.Expiration()
		aud, _ := tok.Audience()
		iss, _ := tok.Issuer()
		sub, _ := tok.Subject()
		jti, _ := tok.JwtID()
		var scope string
		if err := tok.Get(scopeClaim, &scope); err != nil {
			t.Fatal(err)
		}
		if exp.Sub(iat) != serviceTokenTTL || !nbf.Equal(iat) || !slices.Equal(aud, []string{thisService}) || iss != "router" || sub != "router" || jti == "" || scope != "a b" {
			t.Fatalf("unexpected claims iat=%v nbf=%v exp=%v aud=%v iss=%q sub=%q jti=%q scope=%q", iat, nbf, exp, aud, iss, sub, jti, scope)
		}
		if len(header) != 3 || header["kid"] != "router-1" || header["alg"] != AlgMLDSA65 || header["typ"] != "JWT" {
			t.Fatalf("header = %v", header)
		}
	})

	t.Run("user token", func(t *testing.T) {
		t.Parallel()
		plain := newSigner(t, "router", "router-1")
		if _, err := plain.UserToken("user-1", nil); err == nil {
			t.Fatal("expected error without user token configuration")
		}
		s := newSigner(t, "auth", "auth-1", WithUserTokens(userIssuer, 2*time.Hour, userAudience))
		tests := []struct {
			name    string
			subject string
			wallets []string
			roles   []string
			isValid bool
		}{
			{name: "valid", subject: "user-1", wallets: []string{solWallet}, roles: []string{"trader"}, isValid: true},
			{name: "no wallets or roles", subject: "user-1", isValid: true},
			{name: "empty subject", subject: ""},
			{name: "empty wallet", subject: "user-1", wallets: []string{""}},
			{name: "role with whitespace", subject: "user-1", roles: []string{"a b"}},
		}
		for _, tt := range tests {
			t.Run(tt.name, func(t *testing.T) {
				t.Parallel()
				raw, err := s.UserToken(tt.subject, tt.wallets, tt.roles...)
				if (err == nil) != tt.isValid {
					t.Fatalf("err = %v, expected valid=%v", err, tt.isValid)
				}
				if !tt.isValid {
					return
				}
				_, tok := decodeToken(t, raw)
				iss, _ := tok.Issuer()
				iat, _ := tok.IssuedAt()
				exp, _ := tok.Expiration()
				if iss != userIssuer || exp.Sub(iat) != 2*time.Hour || tok.Has(walletsClaim) != (len(tt.wallets) > 0) || tok.Has(rolesClaim) != (len(tt.roles) > 0) {
					t.Fatalf("unexpected user token claims iss=%q lifetime=%v", iss, exp.Sub(iat))
				}
			})
		}
		for _, opt := range []SignerOption{
			WithUserTokens("", 0, userAudience),
			WithUserTokens(userIssuer, 0),
			WithUserTokens(userIssuer, 48*time.Hour, userAudience),
			WithUserTokens(userIssuer, 0, ""),
		} {
			if _, err := NewSigner("auth", newSeed(t), "auth-1", opt); err == nil {
				t.Fatal("expected invalid user token configuration to fail")
			}
		}
	})

	t.Run("jwks handler", func(t *testing.T) {
		t.Parallel()
		prev, err := mldsa.GenerateKey(mldsa.MLDSA65())
		if err != nil {
			t.Fatal(err)
		}
		s := newSigner(t, "router", "router-2", WithPublicKey("router-1", prev.PublicKey()))

		rec := httptest.NewRecorder()
		s.JWKSHandler().ServeHTTP(rec, httptest.NewRequest(http.MethodGet, JWKSPath, nil))
		if rec.Code != http.StatusOK || rec.Header().Get("Content-Type") != "application/json" {
			t.Fatalf("status=%d content-type=%q", rec.Code, rec.Header().Get("Content-Type"))
		}
		var doc struct {
			Keys []map[string]any `json:"keys"`
		}
		if err := json.Unmarshal(rec.Body.Bytes(), &doc); err != nil {
			t.Fatal(err)
		}
		if len(doc.Keys) != 2 {
			t.Fatalf("expected 2 keys, got %d", len(doc.Keys))
		}
		for i, k := range doc.Keys {
			if k["kty"] != "AKP" || k["use"] != "sig" || k["alg"] != AlgMLDSA65 || k["pub"] == nil || len(k) != 5 {
				t.Fatalf("key %d has unexpected fields: %v", i, k)
			}
		}
		if doc.Keys[0]["kid"] != "router-2" || doc.Keys[1]["kid"] != "router-1" {
			t.Fatalf("unexpected kids: %v %v", doc.Keys[0]["kid"], doc.Keys[1]["kid"])
		}

		post := httptest.NewRecorder()
		s.JWKSHandler().ServeHTTP(post, httptest.NewRequest(http.MethodPost, JWKSPath, nil))
		if post.Code != http.StatusMethodNotAllowed {
			t.Fatalf("POST status = %d", post.Code)
		}
		if _, err := NewSigner("router", newSeed(t), "router-1", WithPublicKey("router-1", prev.PublicKey())); err == nil {
			t.Fatal("expected duplicate kid error")
		}
		small, err := mldsa.GenerateKey(mldsa.MLDSA44())
		if err != nil {
			t.Fatal(err)
		}
		if _, err := NewSigner("router", newSeed(t), "router-3", WithPublicKey("router-1", small.PublicKey())); err == nil {
			t.Fatal("expected ML-DSA-44 public key to be refused")
		}
	})

	t.Run("key formats", func(t *testing.T) {
		t.Parallel()
		priv, err := mldsa.GenerateKey(mldsa.MLDSA65())
		if err != nil {
			t.Fatal(err)
		}
		der, err := x509.MarshalPKCS8PrivateKey(priv)
		if err != nil {
			t.Fatal(err)
		}
		_, edPriv, err := ed25519.GenerateKey(rand.Reader)
		if err != nil {
			t.Fatal(err)
		}
		edDER, err := x509.MarshalPKCS8PrivateKey(edPriv)
		if err != nil {
			t.Fatal(err)
		}
		smallPriv, err := mldsa.GenerateKey(mldsa.MLDSA44())
		if err != nil {
			t.Fatal(err)
		}
		smallDER, err := x509.MarshalPKCS8PrivateKey(smallPriv)
		if err != nil {
			t.Fatal(err)
		}
		ecPriv, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
		if err != nil {
			t.Fatal(err)
		}
		ecDER, err := x509.MarshalPKCS8PrivateKey(ecPriv)
		if err != nil {
			t.Fatal(err)
		}
		tests := []struct {
			name    string
			key     string
			isValid bool
		}{
			{name: "base64 seed", key: base64.StdEncoding.EncodeToString(priv.Bytes()), isValid: true},
			{name: "pkcs8 pem", key: string(pem.EncodeToMemory(&pem.Block{Type: "PRIVATE KEY", Bytes: der})), isValid: true},
			{name: "short seed", key: base64.StdEncoding.EncodeToString([]byte("short"))},
			{name: "not base64", key: "!!!"},
			{name: "ecdsa pem", key: string(pem.EncodeToMemory(&pem.Block{Type: "PRIVATE KEY", Bytes: ecDER}))},
			{name: "ed25519 pem", key: string(pem.EncodeToMemory(&pem.Block{Type: "PRIVATE KEY", Bytes: edDER}))},
			{name: "ml-dsa-44 pem", key: string(pem.EncodeToMemory(&pem.Block{Type: "PRIVATE KEY", Bytes: smallDER}))},
			{name: "empty"},
		}
		for _, tt := range tests {
			t.Run(tt.name, func(t *testing.T) {
				t.Parallel()
				_, err := NewSigner("router", tt.key, "router-1")
				if (err == nil) != tt.isValid {
					t.Fatalf("err = %v, expected valid=%v", err, tt.isValid)
				}
			})
		}
	})
}

// These are the project and issuer a Stytch staff project puts in its session JWTs, and the local dev issuer.
const (
	stytchProject = "project-test-00000000-0000-0000-0000-000000000000"
	stytchIssuer  = "stytch.com/" + stytchProject
	stytchMember  = "member-test-fde03dd1-fff7-4b3c-9b31-ead3fbc224de"
	devIssuer     = "ultrafinance-dev-staff"
)

// newRSAKey makes an RS256 private key of the given size with the given id.
func newRSAKey(t *testing.T, bits int, kid string) jwk.Key {
	t.Helper()
	raw, err := rsa.GenerateKey(rand.Reader, bits)
	if err != nil {
		t.Fatal(err)
	}
	key, err := jwk.Import(raw)
	if err != nil {
		t.Fatal(err)
	}
	if err := key.Set(jwk.KeyIDKey, kid); err != nil {
		t.Fatal(err)
	}
	if err := key.Set(jwk.AlgorithmKey, jwa.RS256()); err != nil {
		t.Fatal(err)
	}
	return key
}

// stytchClaims returns the fields of a Stytch B2B session JWT for one member.
func stytchClaims(now time.Time) map[string]any {
	return map[string]any{
		"iss": stytchIssuer,
		"sub": stytchMember,
		"aud": []string{stytchProject},
		"iat": now.Unix(),
		"nbf": now.Unix(),
		"exp": now.Add(5 * time.Minute).Unix(),
		"https://stytch.com/session": map[string]any{
			"id": "member-session-test-1", "started_at": now.Format(time.RFC3339), "roles": []string{"stytch_member"},
		},
		"https://stytch.com/organization": map[string]any{"organization_id": "organization-test-1", "slug": "ultrafinance"},
	}
}

// stytchFixture holds a verifier trusting a Stytch issuer with RS256 and the dev issuer with its defaults.
type stytchFixture struct {
	verifier *Verifier
	stytch   *jwksServer
	dev      *jwksServer
	key      jwk.Key
	devKey   jwk.Key
}

// newStytchFixture serves a Stytch key set and a dev key set, both holding an RS256 key, and trusts only Stytch for RS256, with its project id as audience.
func newStytchFixture(t *testing.T, cooldown time.Duration) *stytchFixture {
	t.Helper()
	key := newRSAKey(t, 2048, "stytch-1")
	stytch := newJWKSServer(t, jwksOf(t, newSigner(t, "unused", "unused-1"), key))
	devKey := newKey(t, jwa.ES256(), "uf-dev-issuer")
	dev := newJWKSServer(t, jwksOf(t, newSigner(t, "unused", "unused-2"), key, devKey))
	f := newFetcher(t, cooldown,
		Issuer{Name: stytchIssuer, JWKSURL: stytch.url, Kind: User, AllowedAlgs: []string{AlgRS256}, Audience: stytchProject},
		Issuer{Name: devIssuer, JWKSURL: dev.url, Kind: User},
	)
	if err := f.FetchOnStartup(context.Background()); err != nil {
		t.Fatal(err)
	}
	return &stytchFixture{verifier: NewVerifier(f), stytch: stytch, dev: dev, key: key, devKey: devKey}
}

// hmacToken signs claims with HS256 under the given secret and key id, as an algorithm confusion attacker would.
func hmacToken(t *testing.T, secret []byte, kid string, claims map[string]any) string {
	t.Helper()
	h, err := json.Marshal(map[string]any{"alg": "HS256", "kid": kid, "typ": "JWT"})
	if err != nil {
		t.Fatal(err)
	}
	payload, err := json.Marshal(claims)
	if err != nil {
		t.Fatal(err)
	}
	b64 := base64.RawURLEncoding.EncodeToString
	input := b64(h) + "." + b64(payload)
	mac := hmac.New(sha256.New, secret)
	mac.Write([]byte(input))
	return input + "." + b64(mac.Sum(nil))
}

// TestStytchRS256 checks that RS256 session JWTs are accepted only from the issuer that opted in, with every other check still applied.
func TestStytchRS256(t *testing.T) {
	t.Run("accepted from the pinned stytch issuer", func(t *testing.T) {
		t.Parallel()
		fx := newStytchFixture(t, time.Second)
		c, err := fx.verifier.Verify(context.Background(), sign(t, jwa.RS256(), fx.key, stytchClaims(time.Now())))
		if err != nil {
			t.Fatalf("verify: %v", err)
		}
		if c.Kind != User || c.Subject != stytchMember || c.Issuer != stytchIssuer || len(c.Roles) != 0 {
			t.Fatalf("unexpected claims %+v", c)
		}
	})

	t.Run("refused from the dev issuer", func(t *testing.T) {
		t.Parallel()
		fx := newStytchFixture(t, time.Second)
		_, err := fx.verifier.Verify(context.Background(), sign(t, jwa.RS256(), fx.key, with(stytchClaims(time.Now()), "iss", devIssuer)))
		if got := reasonOf(t, err); got != reasonAlgorithm {
			t.Fatalf("reason = %q", got)
		}
	})

	t.Run("dev issuer still accepts es256 for the guard audience", func(t *testing.T) {
		t.Parallel()
		fx := newStytchFixture(t, time.Second)
		r := gin.New()
		r.GET("/", RequireUserJWT(fx.verifier, thisService), func(c *gin.Context) { c.Status(http.StatusOK) })
		for aud, want := range map[string]int{thisService: http.StatusOK, stytchProject: http.StatusUnauthorized} {
			req := httptest.NewRequest(http.MethodGet, "/", nil)
			req.Header.Set("Authorization", "Bearer "+sign(t, jwa.ES256(), fx.devKey, with(stytchClaims(time.Now()), "iss", devIssuer, "aud", []string{aud})))
			rec := httptest.NewRecorder()
			r.ServeHTTP(rec, req)
			if rec.Code != want {
				t.Fatalf("dev token for %s: status %d, expected %d", aud, rec.Code, want)
			}
		}
	})

	t.Run("refused from any other issuer", func(t *testing.T) {
		t.Parallel()
		fx := newStytchFixture(t, time.Second)
		_, err := fx.verifier.Verify(context.Background(), sign(t, jwa.RS256(), fx.key, with(stytchClaims(time.Now()), "iss", "stytch.com/project-live-other")))
		if got := reasonOf(t, err); got != reasonUnknownIssuer {
			t.Fatalf("reason = %q", got)
		}
	})

	t.Run("wrong audience refused", func(t *testing.T) {
		t.Parallel()
		fx := newStytchFixture(t, time.Second)
		r := gin.New()
		r.GET("/", RequireUserJWT(fx.verifier, thisService), func(c *gin.Context) { c.Status(http.StatusOK) })
		for name, aud := range map[string]any{"right": []string{stytchProject}, "wrong": []string{"project-live-other"}, "service": []string{thisService}} {
			req := httptest.NewRequest(http.MethodGet, "/", nil)
			req.Header.Set("Authorization", "Bearer "+sign(t, jwa.RS256(), fx.key, with(stytchClaims(time.Now()), "aud", aud)))
			rec := httptest.NewRecorder()
			r.ServeHTTP(rec, req)
			want := http.StatusUnauthorized
			if name == "right" {
				want = http.StatusOK
			}
			if rec.Code != want {
				t.Fatalf("%s audience: status %d, expected %d", name, rec.Code, want)
			}
		}
	})

	t.Run("expired token refused", func(t *testing.T) {
		t.Parallel()
		fx := newStytchFixture(t, time.Second)
		past := time.Now().Add(-10 * time.Minute)
		_, err := fx.verifier.Verify(context.Background(), sign(t, jwa.RS256(), fx.key, stytchClaims(past)))
		if got := reasonOf(t, err); got != reasonClaims {
			t.Fatalf("reason = %q", got)
		}
	})

	t.Run("small rsa key refused", func(t *testing.T) {
		t.Parallel()
		fx := newStytchFixture(t, time.Hour)
		weak, err := rsa.GenerateKey(rand.Reader, 1024)
		if err != nil {
			t.Fatal(err)
		}
		b64 := base64.RawURLEncoding.EncodeToString
		jwkWeak := fmt.Sprintf(`{"kty":"RSA","use":"sig","alg":"RS256","kid":"stytch-weak","n":%q,"e":%q}`,
			b64(weak.N.Bytes()), b64(big.NewInt(int64(weak.E)).Bytes()))
		fx.stytch.set([]byte(`{"keys":[` + jwkWeak + `]}`))
		h, err := json.Marshal(map[string]any{"alg": "RS256", "kid": "stytch-weak", "typ": "JWT"})
		if err != nil {
			t.Fatal(err)
		}
		payload, err := json.Marshal(stytchClaims(time.Now()))
		if err != nil {
			t.Fatal(err)
		}
		input := b64(h) + "." + b64(payload)
		digest := sha256.Sum256([]byte(input))
		sig, err := rsa.SignPKCS1v15(rand.Reader, weak, crypto.SHA256, digest[:])
		if err != nil {
			t.Fatal(err)
		}
		_, err = fx.verifier.Verify(context.Background(), input+"."+b64(sig))
		if got := reasonOf(t, err); got != reasonUnknownKey {
			t.Fatalf("reason = %q", got)
		}
	})

	t.Run("hs256 signed with the public key refused", func(t *testing.T) {
		t.Parallel()
		fx := newStytchFixture(t, time.Second)
		pub, err := fx.key.PublicKey()
		if err != nil {
			t.Fatal(err)
		}
		var raw rsa.PublicKey
		if err := jwk.Export(pub, &raw); err != nil {
			t.Fatal(err)
		}
		der, err := x509.MarshalPKIXPublicKey(&raw)
		if err != nil {
			t.Fatal(err)
		}
		pemKey := pem.EncodeToMemory(&pem.Block{Type: "PUBLIC KEY", Bytes: der})
		jwkJSON, err := json.Marshal(pub)
		if err != nil {
			t.Fatal(err)
		}
		for _, secret := range [][]byte{pemKey, der, jwkJSON} {
			_, err := fx.verifier.Verify(context.Background(), hmacToken(t, secret, "stytch-1", stytchClaims(time.Now())))
			if got := reasonOf(t, err); got != reasonAlgorithm {
				t.Fatalf("reason = %q", got)
			}
		}
	})

	t.Run("unknown kid fetches the key set once", func(t *testing.T) {
		t.Parallel()
		fx := newStytchFixture(t, time.Hour)
		rotated := newRSAKey(t, 2048, "stytch-2")
		fx.stytch.set(jwksOf(t, newSigner(t, "unused", "unused-4"), fx.key, rotated))
		before := fx.stytch.hits.Load()
		if _, err := fx.verifier.Verify(context.Background(), sign(t, jwa.RS256(), rotated, stytchClaims(time.Now()))); err != nil {
			t.Fatalf("rotated key after unknown kid refresh: %v", err)
		}
		if got := fx.stytch.hits.Load() - before; got != 1 {
			t.Fatalf("expected exactly one refetch, got %d", got)
		}
		_, err := fx.verifier.Verify(context.Background(), sign(t, jwa.RS256(), newRSAKey(t, 2048, "stytch-3"), stytchClaims(time.Now())))
		if got := reasonOf(t, err); got != reasonUnknownKey {
			t.Fatalf("reason = %q", got)
		}
		if got := fx.stytch.hits.Load() - before; got != 1 {
			t.Fatalf("expected the cooldown to stop a second refetch, got %d fetches", got)
		}
	})

	t.Run("algorithm settings", func(t *testing.T) {
		t.Parallel()
		for _, names := range [][]string{{AlgRS256}, {AlgEdDSA, AlgES256}, {AlgMLDSA65, AlgRS256}} {
			if err := CheckAlgorithms(User, names); err != nil {
				t.Fatalf("%v: %v", names, err)
			}
		}
		for _, names := range [][]string{nil, {"HS256"}, {"none"}, {"RS384"}, {"PS256"}, {"rs256"}} {
			if err := CheckAlgorithms(User, names); err == nil {
				t.Fatalf("%v: expected an error", names)
			}
		}
		if err := CheckAlgorithms(Service, []string{AlgRS256}); err == nil {
			t.Fatal("expected RS256 to be refused for a service issuer")
		}
	})
}
