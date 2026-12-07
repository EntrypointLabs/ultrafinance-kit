// Shared rate limits: a store decides whether one more request from a caller fits its allowance. The Redis store
// keeps each caller's allowance in Redis with a single script (the generic cell rate algorithm, timed by Redis's own
// clock), so every replica draws from the same allowance and three replicas admit what one would. The memory store
// keeps allowances in this process only, for tests and local development; the counter package puts Postgres behind
// Redis for production.

package middleware

import (
	"context"
	"fmt"
	"math"
	"time"

	"github.com/redis/go-redis/v9"
	"golang.org/x/time/rate"
)

// DefaultRateLimitRedisPrefix is the text put in front of every rate limit key stored in Redis.
const DefaultRateLimitRedisPrefix = "ratelimit:"

// RateLimitStore takes one request from a caller's allowance of rps per second with bursts of burst, returning zero when it fits or how long to wait.
type RateLimitStore interface {
	Take(ctx context.Context, key string, rps float64, burst int) (time.Duration, error)
}

// gcraScript admits a request when its theoretical arrival time minus the burst allowance is not in the future,
// using microseconds from Redis's clock; it returns 0 when admitted or the microseconds to wait.
var gcraScript = redis.NewScript(`
local t = redis.call('TIME')
local now = tonumber(t[1]) * 1000000 + tonumber(t[2])
local interval = tonumber(ARGV[1])
local tolerance = tonumber(ARGV[2])
local tat = tonumber(redis.call('GET', KEYS[1]) or now)
if tat < now then tat = now end
local nxt = tat + interval
local wait = nxt - tolerance - now
if wait > 0 then return math.ceil(wait) end
redis.call('SET', KEYS[1], string.format('%.0f', nxt), 'PX', math.ceil((nxt - now) / 1000) + 1)
return 0
`)

// RedisRateLimitStore keeps every caller's allowance in Redis so all server instances share it.
type RedisRateLimitStore struct {
	client redis.UniversalClient
	prefix string
}

// NewRedisRateLimitStore returns a store that keeps allowances in Redis under prefix, or the default prefix when empty.
func NewRedisRateLimitStore(client redis.UniversalClient, prefix string) *RedisRateLimitStore {
	if prefix == "" {
		prefix = DefaultRateLimitRedisPrefix
	}
	return &RedisRateLimitStore{client: client, prefix: prefix}
}

// Take uses one request of key's shared allowance, or returns how long to wait without using anything.
func (s *RedisRateLimitStore) Take(ctx context.Context, key string, rps float64, burst int) (time.Duration, error) {
	if rps <= 0 || burst < 1 {
		return 0, fmt.Errorf("ratelimit: rps must be positive and burst at least 1")
	}
	interval := math.Max(1, math.Round(1e6/rps))
	tolerance := interval * float64(burst)
	wait, err := gcraScript.Run(ctx, s.client, []string{s.prefix + key}, interval, tolerance).Int64()
	if err != nil {
		return 0, fmt.Errorf("ratelimit: redis: %w", err)
	}
	return time.Duration(wait) * time.Microsecond, nil
}

// MemoryRateLimitStore keeps allowances in this process only, so each server instance has its own.
type MemoryRateLimitStore struct {
	set *limiterSet
	now func() time.Time
}

// NewMemoryRateLimitStore returns a store tracking at most maxKeys callers, forgetting those quiet for idleTTL.
func NewMemoryRateLimitStore(maxKeys int, idleTTL time.Duration) *MemoryRateLimitStore {
	return &MemoryRateLimitStore{set: newLimiterSet(rate.Inf, 1, maxKeys, idleTTL), now: time.Now}
}

// Take uses one request of key's allowance in this process, or returns how long to wait without using anything.
func (s *MemoryRateLimitStore) Take(_ context.Context, key string, rps float64, burst int) (time.Duration, error) {
	return s.set.reserveWith(key, s.now(), rate.Limit(rps), burst), nil
}
