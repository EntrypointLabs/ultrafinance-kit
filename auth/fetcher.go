// Downloads and caches each trusted issuer's public keys. AKP keys become ML-DSA-65 keys, other kinds go through the JOSE
// library, and encryption keys, RSA under 2048 bits, duplicate ids and unreadable entries are dropped. A stale set is
// refetched by one caller while others keep the old one, and an unknown key id refetches at most once per cooldown, so a
// dead key server never takes the service down.

package auth

import (
	"cmp"
	"context"
	"crypto/mldsa"
	"crypto/rsa"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"slices"
	"sync"
	"sync/atomic"
	"time"

	"github.com/lestrrat-go/jwx/v3/jwa"
	"github.com/lestrrat-go/jwx/v3/jwk"
	"golang.org/x/time/rate"

	"github.com/EntrypointLabs/ultrafinance-kit/pqtls"
)

// These settings control token lifetimes and how often public keys are downloaded.
const (
	maxServiceLifetime  = 5 * time.Minute
	defaultUserLifetime = 24 * time.Hour
	refreshInterval     = 5 * time.Minute
	refreshCooldown     = 10 * time.Second
	fetchTimeout        = 5 * time.Second
	maxJWKSBytes        = 64 << 10
	minRSABits          = 2048
)

// These are the default and the known signing methods; RS256 is never a default, so only an issuer that lists it accepts it.
var (
	defaultUserAlgs    = []string{AlgMLDSA65, AlgEdDSA, AlgES256}
	defaultServiceAlgs = []string{AlgMLDSA65}
	supportedAlgs      = []string{AlgMLDSA65, AlgEdDSA, AlgES256, AlgRS256}
)

// These are the classical signing methods a user issuer may list next to ML-DSA-65.
const (
	AlgEdDSA = "EdDSA"
	AlgES256 = "ES256"
	AlgRS256 = "RS256"
)

// Issuer describes a trusted token maker, where to download its keys and, for a user issuer, an audience that replaces the guard's.
type Issuer struct {
	Name             string
	JWKSURL          string
	Kind             Kind
	AllowedAlgs      []string
	Audience         string
	MaxLifetime      time.Duration
	TrustAllAccounts bool
}

// Key is one published public key: its id, its signing method and the key itself.
type Key struct {
	ID      string
	Alg     string
	pq      *mldsa.PublicKey
	classic jwk.Key
}

// JWKSFetcher downloads and caches the public keys of every trusted issuer.
type JWKSFetcher struct {
	client  *http.Client
	issuers map[string]*issuer
	sets    map[string]*keySet
	urls    []string
	pending []string
}

// issuer is a checked issuer setup with its allowed signing methods and refresh limiter.
type issuer struct {
	Issuer
	algs    []string
	refresh rate.Sometimes
}

// keySet holds the keys last downloaded from one address and when they were fetched.
type keySet struct {
	mu         sync.RWMutex
	keys       map[string]Key
	fetchedAt  time.Time
	refreshing atomic.Bool
}

// NewJWKSFetcher checks the issuer list and prepares a key cache for each distinct address.
func NewJWKSFetcher(issuers ...Issuer) (*JWKSFetcher, error) {
	if len(issuers) == 0 {
		return nil, errors.New("auth: at least one issuer is required")
	}
	f := &JWKSFetcher{
		client: &http.Client{
			Timeout:   fetchTimeout,
			Transport: pqtls.Transport(),
			CheckRedirect: func(*http.Request, []*http.Request) error {
				return http.ErrUseLastResponse
			},
		},
		issuers: make(map[string]*issuer, len(issuers)),
		sets:    make(map[string]*keySet),
	}
	for _, ic := range issuers {
		if _, dup := f.issuers[ic.Name]; dup {
			return nil, fmt.Errorf("auth: duplicate issuer %q", ic.Name)
		}
		is, err := newIssuer(ic)
		if err != nil {
			return nil, err
		}
		f.issuers[ic.Name] = is
		if _, ok := f.sets[is.JWKSURL]; !ok {
			f.sets[is.JWKSURL] = &keySet{}
			f.urls = append(f.urls, is.JWKSURL)
		}
	}
	return f, nil
}

// newIssuer checks one issuer setup and fills in default signing methods and lifetimes.
func newIssuer(ic Issuer) (*issuer, error) {
	if ic.Name == "" {
		return nil, errors.New("auth: issuer name is required")
	}
	if err := checkJWKSURL(ic.JWKSURL); err != nil {
		return nil, fmt.Errorf("auth: issuer %q: %w", ic.Name, err)
	}
	if ic.MaxLifetime < 0 {
		return nil, fmt.Errorf("auth: issuer %q: max lifetime must not be negative", ic.Name)
	}
	var defaultAlgs []string
	switch ic.Kind {
	case User:
		if ic.Audience != "" && !validSubject(ic.Audience) {
			return nil, fmt.Errorf("auth: issuer %q: audience is not valid text", ic.Name)
		}
		if ic.TrustAllAccounts {
			return nil, fmt.Errorf("auth: issuer %q: trust all accounts applies only to service issuers", ic.Name)
		}
		defaultAlgs = defaultUserAlgs
		ic.MaxLifetime = cmp.Or(ic.MaxLifetime, defaultUserLifetime)
	case Service:
		if ic.Audience != "" {
			return nil, fmt.Errorf("auth: issuer %q: a service issuer always uses the guard's audience", ic.Name)
		}
		defaultAlgs = defaultServiceAlgs
		ic.MaxLifetime = cmp.Or(ic.MaxLifetime, maxServiceLifetime)
		if ic.MaxLifetime > maxServiceLifetime {
			return nil, fmt.Errorf("auth: issuer %q: service token lifetime exceeds %s", ic.Name, maxServiceLifetime)
		}
	default:
		return nil, fmt.Errorf("auth: issuer %q: kind must be user or service", ic.Name)
	}
	if len(ic.AllowedAlgs) == 0 {
		ic.AllowedAlgs = defaultAlgs
	}
	if err := CheckAlgorithms(ic.Kind, ic.AllowedAlgs); err != nil {
		return nil, fmt.Errorf("auth: issuer %q: %w", ic.Name, err)
	}
	return &issuer{
		Issuer:  ic,
		algs:    slices.Clone(ic.AllowedAlgs),
		refresh: rate.Sometimes{Interval: refreshCooldown},
	}, nil
}

// CheckAlgorithms reports an error unless every name is ML-DSA-65 for a service, or ML-DSA-65, EdDSA, ES256 or RS256 for a user.
func CheckAlgorithms(kind Kind, names []string) error {
	if len(names) == 0 {
		return errors.New("at least one algorithm is required")
	}
	for _, name := range names {
		if kind == Service && name != AlgMLDSA65 {
			return fmt.Errorf("service tokens must use %s", AlgMLDSA65)
		}
		if !slices.Contains(supportedAlgs, name) {
			return fmt.Errorf("algorithm %q is not allowed", name)
		}
	}
	return nil
}

// FetchOnStartup downloads every issuer's keys now; only a failed user issuer is an error, since services start in any order and their keys load on first use.
func (f *JWKSFetcher) FetchOnStartup(ctx context.Context) error {
	var errs []error
	var pending []string
	for _, u := range f.urls {
		fetchErr := f.fetch(ctx, u)
		if fetchErr == nil {
			continue
		}
		if f.onlyServices(u) {
			pending = append(pending, u)
			continue
		}
		errs = append(errs, fetchErr)
	}
	f.pending = pending
	return errors.Join(errs...)
}

// Pending lists the service key addresses the startup fetch could not reach.
func (f *JWKSFetcher) Pending() []string {
	return f.pending
}

// onlyServices reports whether every issuer that publishes its keys at an address is a service.
func (f *JWKSFetcher) onlyServices(jwksURL string) bool {
	for _, is := range f.issuers {
		if is.JWKSURL == jwksURL && is.Kind != Service {
			return false
		}
	}
	return true
}

// GetKey finds an issuer's public key by id, downloading the keys again at most once in a while if it is missing.
func (f *JWKSFetcher) GetKey(ctx context.Context, issuer, kid string) (Key, error) {
	is, ok := f.issuers[issuer]
	if !ok {
		return Key{}, fmt.Errorf("auth: unknown issuer %q", issuer)
	}
	f.refreshIfStale(ctx, is.JWKSURL)
	if key, ok := f.lookup(is.JWKSURL, kid); ok {
		return key, nil
	}
	var refreshErr error
	is.refresh.Do(func() {
		refreshErr = f.fetch(ctx, is.JWKSURL)
	})
	if key, ok := f.lookup(is.JWKSURL, kid); ok {
		return key, nil
	}
	if refreshErr != nil {
		return Key{}, fmt.Errorf("auth: refreshing jwks for issuer %q: %w", issuer, refreshErr)
	}
	return Key{}, fmt.Errorf("auth: key id %q not found for issuer %q", kid, issuer)
}

// Upstreams returns each issuer's key address by a "jwks <issuer>" name, for the startup TLS readiness log.
func (f *JWKSFetcher) Upstreams() map[string]string {
	out := make(map[string]string, len(f.issuers))
	for name, is := range f.issuers {
		out["jwks "+name] = is.JWKSURL
	}
	return out
}

// Close releases nothing today; it stays so callers keep closing the fetcher when they are done.
func (f *JWKSFetcher) Close() error {
	return nil
}

// refreshIfStale lets one caller download a set older than the refresh interval while the rest keep the old keys.
func (f *JWKSFetcher) refreshIfStale(ctx context.Context, jwksURL string) {
	set := f.sets[jwksURL]
	set.mu.RLock()
	stale := !set.fetchedAt.IsZero() && time.Since(set.fetchedAt) > refreshInterval
	set.mu.RUnlock()
	if !stale || !set.refreshing.CompareAndSwap(false, true) {
		return
	}
	defer set.refreshing.Store(false)
	_ = f.fetch(ctx, jwksURL)
}

// lookup finds a key by id in the cached set for an address.
func (f *JWKSFetcher) lookup(jwksURL, kid string) (Key, bool) {
	set := f.sets[jwksURL]
	set.mu.RLock()
	defer set.mu.RUnlock()
	key, ok := set.keys[kid]
	return key, ok
}

// fetch downloads one key set and replaces the cached one only when the download and parse succeed.
func (f *JWKSFetcher) fetch(ctx context.Context, jwksURL string) error {
	ctx, cancel := context.WithTimeout(ctx, fetchTimeout)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, jwksURL, nil)
	if err != nil {
		return fmt.Errorf("auth: fetching jwks %q: %w", jwksURL, err)
	}
	resp, err := f.client.Do(req)
	if err != nil {
		return fmt.Errorf("auth: fetching jwks %q: %w", jwksURL, err)
	}
	defer func() { _ = resp.Body.Close() }()
	if resp.StatusCode != http.StatusOK {
		return fmt.Errorf("auth: fetching jwks %q: status %d", jwksURL, resp.StatusCode)
	}
	body, err := io.ReadAll(io.LimitReader(resp.Body, maxJWKSBytes+1))
	if err != nil {
		return fmt.Errorf("auth: reading jwks %q: %w", jwksURL, err)
	}
	if len(body) > maxJWKSBytes {
		return fmt.Errorf("auth: jwks %q is larger than %d bytes", jwksURL, maxJWKSBytes)
	}
	keys, err := parseJWKS(body)
	if err != nil {
		return fmt.Errorf("auth: jwks %q: %w", jwksURL, err)
	}
	set := f.sets[jwksURL]
	set.mu.Lock()
	set.keys, set.fetchedAt = keys, time.Now()
	set.mu.Unlock()
	return nil
}

// parseJWKS reads every usable signing key of a key set by id and refuses a set that repeats an id.
func parseJWKS(body []byte) (map[string]Key, error) {
	var doc struct {
		Keys []json.RawMessage `json:"keys"`
	}
	if err := json.Unmarshal(body, &doc); err != nil {
		return nil, fmt.Errorf("parsing key set: %w", err)
	}
	keys := make(map[string]Key, len(doc.Keys))
	seen := make(map[string]bool, len(doc.Keys))
	for _, raw := range doc.Keys {
		key, ok := parseKey(raw)
		if !ok {
			continue
		}
		if seen[key.ID] {
			return nil, fmt.Errorf("duplicate key id %q", key.ID)
		}
		seen[key.ID] = true
		keys[key.ID] = key
	}
	return keys, nil
}

// parseKey reads one JWK into a usable signing key, or reports false for a key that cannot sign or has no id.
func parseKey(raw json.RawMessage) (Key, bool) {
	var probe struct {
		Kty string `json:"kty"`
		Use string `json:"use"`
	}
	if json.Unmarshal(raw, &probe) != nil || (probe.Use != "" && probe.Use != useSig) {
		return Key{}, false
	}
	if probe.Kty == ktyAKP {
		kid, pub, err := parseAKP(raw)
		if err != nil {
			return Key{}, false
		}
		return Key{ID: kid, Alg: AlgMLDSA65, pq: pub}, true
	}
	key, err := jwk.ParseKey(raw)
	if err != nil {
		return Key{}, false
	}
	if pub, err := key.PublicKey(); err == nil {
		key = pub
	}
	kid, ok := key.KeyID()
	if !ok || kid == "" || !strongEnough(key) {
		return Key{}, false
	}
	var alg string
	if a, ok := key.Algorithm(); ok {
		alg = a.String()
	}
	return Key{ID: kid, Alg: alg, classic: key}, true
}

// strongEnough reports false for an RSA key shorter than 2048 bits; keys of other kinds pass.
func strongEnough(key jwk.Key) bool {
	if key.KeyType() != jwa.RSA() {
		return true
	}
	var pub rsa.PublicKey
	return jwk.Export(key, &pub) == nil && pub.N != nil && pub.N.BitLen() >= minRSABits
}

// checkJWKSURL makes sure a key download address uses https, or plain http only on this machine, and has no password.
func checkJWKSURL(raw string) error {
	u, err := url.Parse(raw)
	if err != nil {
		return fmt.Errorf("invalid jwks url: %w", err)
	}
	if u.User != nil || u.Host == "" {
		return errors.New("jwks url must have a host and no credentials")
	}
	switch u.Scheme {
	case "https":
		return nil
	case "http":
		host := u.Hostname()
		if host == "localhost" || host == "127.0.0.1" {
			return nil
		}
	}
	return errors.New("jwks url must use https outside localhost")
}
