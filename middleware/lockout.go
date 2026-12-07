// Blocks callers that keep failing to sign in. Every answer of 401 counts as one failure against each subject of the
// request (its address, and the API key id or account it named), inside a window kept in a shared store so every
// replica sees the same count; once a subject reaches its limit, its requests are refused with 429 until the window
// ends. A failure is reserved against every subject before the handler runs and refunded unless the answer is 401, so
// a burst of parallel attempts can never let more than the limit through. The refusal never says whether an account or
// key exists. Store keys are hashes, never the subject itself. When the store cannot be reached the request is refused
// with 503 rather than let through unchecked. Failures are reserved and refunded on the request's own context with its
// cancellation removed, so neither a later timeout nor a client hanging up drops or leaks one.

package middleware

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"math"
	"net/http"
	"strconv"
	"sync"
	"time"

	"github.com/gin-gonic/gin"
	"github.com/redis/go-redis/v9"
	"golang.org/x/time/rate"

	"github.com/EntrypointLabs/ultrafinance-kit/audit"
	"github.com/EntrypointLabs/ultrafinance-kit/httperror"
)

// CodeLockedOut is the error code sent while a caller is blocked for failing to sign in too often.
const CodeLockedOut = "locked_out"

// FailureStore counts failures per key inside a window that starts at the first failure; Refund takes back one
// failure of a key whose window is still open, never going below zero.
type FailureStore interface {
	Fail(ctx context.Context, key string, window time.Duration) (int, time.Duration, error)
	Failures(ctx context.Context, key string) (int, time.Duration, error)
	Refund(ctx context.Context, key string) error
}

// Subject is one thing a request's failures count against, with how many failures it may have per window.
type Subject struct {
	Key string
	Max int
}

// LockoutConfig holds the store, the window, how to name a request's subjects and who hears about failures.
type LockoutConfig struct {
	Store     FailureStore
	Window    time.Duration
	Subjects  func(*gin.Context) []Subject
	OnFailure func(c *gin.Context)
	OnLock    func(c *gin.Context, subject Subject)
	OnError   func(error)
}

// reservation is one failure held against a subject while its request runs, and the subject's count with it.
type reservation struct {
	subject Subject
	n       int
}

// Lockout refuses requests from subjects with too many recent failed sign-ins, or with 503 when the store cannot say;
// it reserves a failure against every subject before the handler runs and keeps it only when the answer is 401.
func Lockout(cfg LockoutConfig) gin.HandlerFunc {
	failures := rate.Sometimes{Interval: time.Minute}
	storeFailed := func(err error) {
		if cfg.OnError != nil {
			failures.Do(func() { cfg.OnError(err) })
		}
	}
	return func(c *gin.Context) {
		counted := context.WithoutCancel(c.Request.Context())
		subjects := cfg.Subjects(c)
		held := make([]reservation, 0, len(subjects))
		refund := func() {
			for _, r := range held {
				if err := cfg.Store.Refund(counted, lockoutKey(r.subject.Key)); err != nil {
					storeFailed(err)
				}
			}
		}
		for _, s := range subjects {
			n, left, err := cfg.Store.Fail(counted, lockoutKey(s.Key), cfg.Window)
			if err != nil {
				refund()
				storeFailed(err)
				httperror.Write(c, httperror.New(http.StatusServiceUnavailable, "unavailable", "lockout store unavailable").Wrap(err))
				return
			}
			held = append(held, reservation{subject: s, n: n})
			if n > s.Max {
				refund()
				c.Header("Retry-After", strconv.Itoa(int(math.Max(1, math.Ceil(left.Seconds())))))
				httperror.Write(c, httperror.New(http.StatusTooManyRequests, CodeLockedOut, "too many failed attempts, try again later"))
				return
			}
		}
		c.Next()
		if c.Writer.Status() != http.StatusUnauthorized {
			refund()
			return
		}
		if cfg.OnFailure != nil {
			cfg.OnFailure(c)
		}
		for _, r := range held {
			if r.n == r.subject.Max && cfg.OnLock != nil {
				cfg.OnLock(c, r.subject)
			}
		}
	}
}

// lockoutKey turns a subject into the hashed key it is counted under.
func lockoutKey(subject string) string {
	sum := sha256.Sum256([]byte(subject))
	return hex.EncodeToString(sum[:16])
}

// FirstIn returns a throttle that is true only for the first use of a key inside its window, counted in store.
func FirstIn(store FailureStore) audit.Throttle {
	return func(ctx context.Context, key string, window time.Duration) (bool, error) {
		n, _, err := store.Fail(ctx, "once:"+lockoutKey(key), window)
		return n == 1, err
	}
}

// failScript adds one failure to a key, starting its window on the first, and returns the count and milliseconds left.
var failScript = redis.NewScript(`
local n = redis.call('INCR', KEYS[1])
if n == 1 then redis.call('PEXPIRE', KEYS[1], ARGV[1]) end
return {n, redis.call('PTTL', KEYS[1])}
`)

// refundScript takes one failure back from a key that still has some, leaving its window as it is.
var refundScript = redis.NewScript(`
local n = tonumber(redis.call('GET', KEYS[1]) or '0')
if n > 0 then redis.call('DECR', KEYS[1]) end
return 0
`)

// RedisFailureStore keeps failure counts in Redis so every replica shares them.
type RedisFailureStore struct {
	client redis.UniversalClient
	prefix string
}

// NewRedisFailureStore returns a store that keeps failure counts in Redis under prefix.
func NewRedisFailureStore(client redis.UniversalClient, prefix string) *RedisFailureStore {
	return &RedisFailureStore{client: client, prefix: prefix}
}

// Fail adds one failure for key and returns the count in its window and the time left in it.
func (s *RedisFailureStore) Fail(ctx context.Context, key string, window time.Duration) (int, time.Duration, error) {
	out, err := failScript.Run(ctx, s.client, []string{s.prefix + key}, window.Milliseconds()).Int64Slice()
	if err != nil || len(out) != 2 {
		return 0, 0, redisFailure(err)
	}
	return int(out[0]), time.Duration(out[1]) * time.Millisecond, nil
}

// Failures returns the count of failures for key in its window and the time left in it.
func (s *RedisFailureStore) Failures(ctx context.Context, key string) (int, time.Duration, error) {
	pipe := s.client.Pipeline()
	get := pipe.Get(ctx, s.prefix+key)
	ttl := pipe.PTTL(ctx, s.prefix+key)
	if _, err := pipe.Exec(ctx); err != nil && !errors.Is(err, redis.Nil) {
		return 0, 0, redisFailure(err)
	}
	n, err := get.Int()
	if errors.Is(err, redis.Nil) {
		return 0, 0, nil
	}
	if err != nil {
		return 0, 0, redisFailure(err)
	}
	return n, ttl.Val(), nil
}

// Refund takes back one failure of key, if it has any.
func (s *RedisFailureStore) Refund(ctx context.Context, key string) error {
	if err := refundScript.Run(ctx, s.client, []string{s.prefix + key}).Err(); err != nil {
		return redisFailure(err)
	}
	return nil
}

// redisFailure wraps a Redis error, or names a malformed reply when there is no error.
func redisFailure(err error) error {
	if err == nil {
		return errors.New("lockout: redis: malformed reply")
	}
	return fmt.Errorf("lockout: redis: %w", err)
}

// failureCount is one key's failures and when its window ends.
type failureCount struct {
	n     int
	until time.Time
}

// MemoryFailureStore keeps failure counts in this process only, forgetting the oldest when it holds too many.
type MemoryFailureStore struct {
	mu      sync.Mutex
	max     int
	entries map[string]failureCount
	now     func() time.Time
}

// NewMemoryFailureStore returns a store holding at most max keys.
func NewMemoryFailureStore(max int) *MemoryFailureStore {
	return &MemoryFailureStore{max: max, entries: map[string]failureCount{}, now: time.Now}
}

// Fail adds one failure for key and returns the count in its window and the time left in it.
func (s *MemoryFailureStore) Fail(_ context.Context, key string, window time.Duration) (int, time.Duration, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	now := s.now()
	e, ok := s.entries[key]
	if !ok || !now.Before(e.until) {
		if len(s.entries) >= s.max {
			s.dropExpiredLocked(now)
		}
		e = failureCount{until: now.Add(window)}
	}
	e.n++
	s.entries[key] = e
	return e.n, e.until.Sub(now), nil
}

// Failures returns the count of failures for key in its window and the time left in it.
func (s *MemoryFailureStore) Failures(_ context.Context, key string) (int, time.Duration, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	now := s.now()
	e, ok := s.entries[key]
	if !ok || !now.Before(e.until) {
		return 0, 0, nil
	}
	return e.n, e.until.Sub(now), nil
}

// Refund takes back one failure of key while its window is open, if it has any.
func (s *MemoryFailureStore) Refund(_ context.Context, key string) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	e, ok := s.entries[key]
	if ok && s.now().Before(e.until) && e.n > 0 {
		e.n--
		s.entries[key] = e
	}
	return nil
}

// dropExpiredLocked forgets finished windows, and everything when none had finished, and expects the lock to be held.
func (s *MemoryFailureStore) dropExpiredLocked(now time.Time) {
	for k, e := range s.entries {
		if !now.Before(e.until) {
			delete(s.entries, k)
		}
	}
	if len(s.entries) >= s.max {
		clear(s.entries)
	}
}
