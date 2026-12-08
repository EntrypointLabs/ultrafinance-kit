// Package counter keeps rate limit and sign-in counts on Redis first, Postgres when Redis fails. A Redis error marks
// the store degraded, is logged at most once a minute and sends calls straight to Postgres for a short pause; the
// first Redis success clears it. A call whose caller hung up is refused without marking Redis down. Without a Redis
// client every call goes to Postgres. An error comes back only when Postgres fails as well or the caller hung up.
package counter

import (
	"context"
	"errors"
	"sync/atomic"
	"time"

	"github.com/redis/go-redis/v9"
	"github.com/uptrace/bun"
	"go.uber.org/zap"
	"golang.org/x/time/rate"

	"github.com/EntrypointLabs/ultrafinance-kit/middleware"
)

// These are how long Redis is skipped after it fails and how often expired Postgres rows are swept while in use.
const (
	DefaultRetryRedis = 5 * time.Second
	sweepEvery        = time.Minute
)

// Store keeps rate limits and failure counts on Redis, answering from Postgres whenever Redis fails.
type Store struct {
	rates     *middleware.RedisRateLimitStore
	failures  *middleware.RedisFailureStore
	db        *Postgres
	log       *zap.Logger
	retry     time.Duration
	skipUntil atomic.Int64
	degraded  atomic.Bool
	report    rate.Sometimes
	sweep     rate.Sometimes
	now       func() time.Time
}

// New returns a store under prefix on client, which may be nil to use Postgres alone, with db as the source of truth.
func New(client redis.UniversalClient, db bun.IDB, prefix string, log *zap.Logger) *Store {
	if log == nil {
		log = zap.NewNop()
	}
	s := &Store{
		db:     NewPostgres(db, prefix),
		log:    log,
		retry:  DefaultRetryRedis,
		report: rate.Sometimes{Interval: time.Minute},
		sweep:  rate.Sometimes{Interval: sweepEvery},
		now:    time.Now,
	}
	if client != nil {
		s.rates = middleware.NewRedisRateLimitStore(client, prefix+"ratelimit:")
		s.failures = middleware.NewRedisFailureStore(client, prefix+"failures:")
	}
	return s
}

// Degraded reports whether Redis failed and Postgres is answering in its place.
func (s *Store) Degraded() bool {
	return s.degraded.Load()
}

// IsDegraded reports whether store is a counter store that lost Redis and is counting in Postgres, for health probes.
func IsDegraded(store any) bool {
	s, ok := store.(interface{ Degraded() bool })
	return ok && s.Degraded()
}

// useRedis reports whether this call should try Redis, which is skipped for a pause after it fails.
func (s *Store) useRedis() bool {
	return s.rates != nil && s.now().UnixNano() >= s.skipUntil.Load()
}

// redisOK clears the degraded mark after Redis answered.
func (s *Store) redisOK() {
	if s.degraded.Swap(false) {
		s.log.Info("business redis is back; rate limits and lockouts use it again")
	}
}

// redisFailed marks the store degraded, pauses Redis for a moment and logs at most once a minute.
func (s *Store) redisFailed(err error) {
	s.degraded.Store(true)
	s.skipUntil.Store(s.now().Add(s.retry).UnixNano())
	s.report.Do(func() {
		s.log.Error("business redis unavailable; rate limits and lockouts are counted in postgres", zap.Error(err))
	})
}

// postgres returns the Postgres counter, sweeping expired rows at most once a minute.
func (s *Store) postgres(ctx context.Context) *Postgres {
	s.sweep.Do(func() {
		if err := s.db.Sweep(context.WithoutCancel(ctx)); err != nil {
			s.log.Warn("limit counter sweep failed", zap.Error(err))
		}
	})
	return s.db
}

// tryBoth runs onRedis while Redis is in use and answers from onPostgres when Redis fails or is paused, but not when the caller hung up.
func tryBoth[T any](ctx context.Context, s *Store, onRedis func() (T, error), onPostgres func(*Postgres) (T, error)) (T, error) {
	if !s.useRedis() {
		return onPostgres(s.postgres(ctx))
	}
	out, err := onRedis()
	if err == nil {
		s.redisOK()
		return out, nil
	}
	if errors.Is(ctx.Err(), context.Canceled) {
		return out, err
	}
	s.redisFailed(err)
	out, pgErr := onPostgres(s.postgres(ctx))
	if pgErr != nil {
		return out, errors.Join(err, pgErr)
	}
	return out, nil
}

// count is a key's failures and the time left in its window.
type count struct {
	n    int
	left time.Duration
}

// countOf wraps a counter call's results so tryBoth can carry them.
func countOf(n int, left time.Duration, err error) (count, error) {
	return count{n: n, left: left}, err
}

// Take uses one request of key's allowance in Redis, or in Postgres when Redis fails.
func (s *Store) Take(ctx context.Context, key string, rps float64, burst int) (time.Duration, error) {
	return tryBoth(ctx, s,
		func() (time.Duration, error) { return s.rates.Take(ctx, key, rps, burst) },
		func(p *Postgres) (time.Duration, error) { return p.Take(ctx, key, rps, burst) })
}

// Fail adds one failure for key in Redis, or in Postgres when Redis fails.
func (s *Store) Fail(ctx context.Context, key string, window time.Duration) (int, time.Duration, error) {
	c, err := tryBoth(ctx, s,
		func() (count, error) { return countOf(s.failures.Fail(ctx, key, window)) },
		func(p *Postgres) (count, error) { return countOf(p.Fail(ctx, key, window)) })
	return c.n, c.left, err
}

// Failures reads key's failures from Redis, or from Postgres when Redis fails.
func (s *Store) Failures(ctx context.Context, key string) (int, time.Duration, error) {
	c, err := tryBoth(ctx, s,
		func() (count, error) { return countOf(s.failures.Failures(ctx, key)) },
		func(p *Postgres) (count, error) { return countOf(p.Failures(ctx, key)) })
	return c.n, c.left, err
}

// Refund takes back one failure of key in Redis, or in Postgres when Redis fails.
func (s *Store) Refund(ctx context.Context, key string) error {
	_, err := tryBoth(ctx, s,
		func() (struct{}, error) { return struct{}{}, s.failures.Refund(ctx, key) },
		func(p *Postgres) (struct{}, error) { return struct{}{}, p.Refund(ctx, key) })
	return err
}

// These lines make the build fail if Store stops meeting the middleware's store contracts.
var (
	_ middleware.RateLimitStore = (*Store)(nil)
	_ middleware.FailureStore   = (*Store)(nil)
)
