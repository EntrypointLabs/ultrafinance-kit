package middleware

import (
	"container/list"
	"math"
	"net/http"
	"strconv"
	"sync"
	"time"

	"github.com/gin-gonic/gin"
	"golang.org/x/time/rate"

	"github.com/EntrypointLabs/ultrafinance-kit/httperror"
)

// These are the default rate limit settings and the error code for rejected requests.
const (
	DefaultRateLimitMaxKeys = 100_000
	DefaultRateLimitIdleTTL = 10 * time.Minute
	CodeRateLimited         = "rate_limited"
)

// RateLimitOption changes one setting of the RateLimit middleware.
type RateLimitOption func(*rateLimitConfig)

// rateLimitConfig holds how callers are identified, how many are tracked and how long they are remembered.
type rateLimitConfig struct {
	key      func(*gin.Context) string
	maxKeys  int
	idleTTL  time.Duration
	now      func() time.Time
	store    RateLimitStore
	onError  func(error)
	name     string
	onReject func(c *gin.Context, key string)
}

// WithRateLimitName counts this limit under its own name, so two limits on the same caller never share an allowance.
func WithRateLimitName(name string) RateLimitOption {
	return func(cfg *rateLimitConfig) {
		cfg.name = name
	}
}

// WithRateLimitOnReject calls fn the first time a caller is refused in each minute, so a flood logs once, not per request.
func WithRateLimitOnReject(fn func(c *gin.Context, key string)) RateLimitOption {
	return func(cfg *rateLimitConfig) {
		cfg.onReject = fn
	}
}

// WithRateLimitKey sets how callers are told apart, instead of by IP address.
func WithRateLimitKey(key func(*gin.Context) string) RateLimitOption {
	return func(cfg *rateLimitConfig) {
		cfg.key = key
	}
}

// WithRateLimitMaxKeys sets how many callers are tracked at once.
func WithRateLimitMaxKeys(n int) RateLimitOption {
	return func(cfg *rateLimitConfig) {
		cfg.maxKeys = n
	}
}

// WithRateLimitIdleTTL sets how long a quiet caller is remembered.
func WithRateLimitIdleTTL(d time.Duration) RateLimitOption {
	return func(cfg *rateLimitConfig) {
		cfg.idleTTL = d
	}
}

// WithRateLimitStore shares allowances through store, such as Redis with Postgres behind it, so every server instance
// counts against one allowance; when the store fails the request is refused with 503, never let through, and onError,
// if set, hears about it about once a minute.
func WithRateLimitStore(store RateLimitStore, onError func(error)) RateLimitOption {
	return func(cfg *rateLimitConfig) {
		cfg.store, cfg.onError = store, onError
	}
}

// RateLimit lets each caller make rps requests per second with short bursts, and rejects extra requests with a retry time.
func RateLimit(rps float64, burst int, opts ...RateLimitOption) gin.HandlerFunc {
	cfg := rateLimitConfig{
		key:     (*gin.Context).ClientIP,
		maxKeys: DefaultRateLimitMaxKeys,
		idleTTL: DefaultRateLimitIdleTTL,
		now:     time.Now,
	}
	for _, opt := range opts {
		opt(&cfg)
	}
	limiters := newLimiterSet(rate.Limit(rps), burst, cfg.maxKeys, cfg.idleTTL)
	rejects := newLimiterSet(rate.Every(time.Minute), 1, cfg.maxKeys, time.Minute)
	failures := rate.Sometimes{Interval: time.Minute}
	return func(c *gin.Context) {
		now := cfg.now()
		key := cfg.key(c)
		if cfg.name != "" {
			key = cfg.name + ":" + key
		}
		var delay time.Duration
		if cfg.store == nil {
			delay = limiters.reserve(key, now)
		} else {
			var err error
			if delay, err = cfg.store.Take(c.Request.Context(), key, rps, burst); err != nil {
				if cfg.onError != nil {
					failures.Do(func() { cfg.onError(err) })
				}
				httperror.Write(c, httperror.New(http.StatusServiceUnavailable, "unavailable", "rate limit store unavailable").Wrap(err))
				return
			}
		}
		if delay == 0 {
			c.Next()
			return
		}
		if cfg.onReject != nil && rejects.reserve(key, now) == 0 {
			cfg.onReject(c, key)
		}
		c.Header("Retry-After", strconv.Itoa(int(math.Ceil(delay.Seconds()))))
		httperror.Write(c, httperror.New(http.StatusTooManyRequests, CodeRateLimited, "rate limit exceeded"))
	}
}

// limiterEntry is one caller's request allowance and when they were last seen.
type limiterEntry struct {
	key      string
	limiter  *rate.Limiter
	lastSeen time.Time
}

// limiterSet tracks a limited number of callers and drops the least recently seen ones first.
type limiterSet struct {
	mu      sync.Mutex
	limit   rate.Limit
	burst   int
	maxKeys int
	idleTTL time.Duration
	order   *list.List
	entries map[string]*list.Element
}

// newLimiterSet creates an empty set of per-caller allowances.
func newLimiterSet(limit rate.Limit, burst, maxKeys int, idleTTL time.Duration) *limiterSet {
	return &limiterSet{
		limit:   limit,
		burst:   burst,
		maxKeys: maxKeys,
		idleTTL: idleTTL,
		order:   list.New(),
		entries: map[string]*list.Element{},
	}
}

// reserve uses up one request for a caller and returns zero, or how long to wait without using anything up.
func (s *limiterSet) reserve(key string, now time.Time) time.Duration {
	return s.reserveWith(key, now, s.limit, s.burst)
}

// reserveWith is reserve for a caller whose allowance is limit per second with bursts of burst.
func (s *limiterSet) reserveWith(key string, now time.Time, limit rate.Limit, burst int) time.Duration {
	limiter := s.limiter(key, now, limit, burst)
	if limiter.Limit() != limit || limiter.Burst() != burst {
		limiter.SetLimitAt(now, limit)
		limiter.SetBurstAt(now, burst)
	}
	reservation := limiter.ReserveN(now, 1)
	if !reservation.OK() {
		return time.Second
	}
	delay := reservation.DelayFrom(now)
	if delay > 0 {
		reservation.CancelAt(now)
	}
	return delay
}

// limiter returns a caller's allowance, creating one of limit and burst and dropping the oldest caller if the set is full.
func (s *limiterSet) limiter(key string, now time.Time, limit rate.Limit, burst int) *rate.Limiter {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.evictIdleLocked(now)
	if el, ok := s.entries[key]; ok {
		entry := el.Value.(*limiterEntry)
		entry.lastSeen = now
		s.order.MoveToFront(el)
		return entry.limiter
	}
	if s.order.Len() >= s.maxKeys {
		s.removeLocked(s.order.Back())
	}
	entry := &limiterEntry{key: key, limiter: rate.NewLimiter(limit, burst), lastSeen: now}
	s.entries[key] = s.order.PushFront(entry)
	return entry.limiter
}

// evictIdleLocked forgets callers that have been quiet too long, and expects the lock to be held.
func (s *limiterSet) evictIdleLocked(now time.Time) {
	for el := s.order.Back(); el != nil; el = s.order.Back() {
		if now.Sub(el.Value.(*limiterEntry).lastSeen) < s.idleTTL {
			return
		}
		s.removeLocked(el)
	}
}

// removeLocked forgets one caller, and expects the lock to be held.
func (s *limiterSet) removeLocked(el *list.Element) {
	if el == nil {
		return
	}
	delete(s.entries, el.Value.(*limiterEntry).key)
	s.order.Remove(el)
}

// len returns how many callers are being tracked.
func (s *limiterSet) len() int {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.order.Len()
}
