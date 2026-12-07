// Keeps request keys in Redis so every server instance shares them. A claim lives only for a short lock time, so
// a request whose server died frees its key soon instead of blocking retries for the whole retry window; the
// finished answer is then kept for the full time. Complete and Release run as one Redis script that checks the
// claim's token, so a request that lost its claim to a later one can never overwrite or free the newer claim.

package middleware

import (
	"context"
	"crypto/rand"
	"encoding/json"
	"errors"
	"fmt"
	"time"

	"github.com/redis/go-redis/v9"
)

// DefaultIdempotencyRedisPrefix is the text put in front of every key stored in Redis.
const DefaultIdempotencyRedisPrefix = "idempotency:"

// DefaultIdempotencyRedisLock is how long a claim holds its key before another request may take it over.
const DefaultIdempotencyRedisLock = 60 * time.Second

// completeScript saves the answer only if the key is unclaimed or still held by the same token.
var completeScript = redis.NewScript(`
local v = redis.call('GET', KEYS[1])
if v then
  local r = cjson.decode(v)
  if r.completed or r.token ~= ARGV[1] then return 0 end
end
redis.call('SET', KEYS[1], ARGV[2], 'PX', ARGV[3])
return 1
`)

// releaseScript deletes the key only if it is still held, unfinished, by the same token.
var releaseScript = redis.NewScript(`
local v = redis.call('GET', KEYS[1])
if not v then return 0 end
local r = cjson.decode(v)
if r.completed or r.token ~= ARGV[1] then return 0 end
return redis.call('DEL', KEYS[1])
`)

// RedisIdempotencyStore keeps request keys and answers in Redis so every server instance shares them.
type RedisIdempotencyStore struct {
	client redis.UniversalClient
	prefix string
	lock   time.Duration
}

// RedisIdempotencyOption changes one optional setting of a Redis store.
type RedisIdempotencyOption func(*RedisIdempotencyStore)

// WithRedisClaimLock sets how long a running request holds its key; make it longer than the request timeout, or 0 to hold it for the full ttl.
func WithRedisClaimLock(d time.Duration) RedisIdempotencyOption {
	return func(s *RedisIdempotencyStore) {
		s.lock = d
	}
}

// NewRedisIdempotencyStore creates a store that uses the given Redis client and key prefix.
func NewRedisIdempotencyStore(client redis.UniversalClient, prefix string, opts ...RedisIdempotencyOption) *RedisIdempotencyStore {
	s := &RedisIdempotencyStore{client: client, prefix: prefix, lock: DefaultIdempotencyRedisLock}
	for _, opt := range opts {
		opt(s)
	}
	return s
}

// Claim reserves a key for a new request, or reports whether an earlier one is running, finished or different.
func (s *RedisIdempotencyStore) Claim(
	ctx context.Context,
	key, fingerprint string,
	ttl time.Duration,
) (IdempotencyRecord, ClaimOutcome, error) {
	claim := IdempotencyRecord{Fingerprint: fingerprint, Token: rand.Text()}
	raw, err := json.Marshal(claim)
	if err != nil {
		return IdempotencyRecord{}, 0, fmt.Errorf("encode idempotency claim: %w", err)
	}
	hold := ttl
	if s.lock > 0 {
		hold = min(s.lock, ttl)
	}
	acquired, err := s.client.SetNX(ctx, s.prefix+key, raw, hold).Result()
	if err != nil {
		return IdempotencyRecord{}, 0, fmt.Errorf("claim idempotency key: %w", err)
	}
	if acquired {
		return claim, ClaimAcquired, nil
	}
	raw, err = s.client.Get(ctx, s.prefix+key).Bytes()
	if errors.Is(err, redis.Nil) {
		return IdempotencyRecord{}, ClaimInFlight, nil
	}
	if err != nil {
		return IdempotencyRecord{}, 0, fmt.Errorf("read idempotency key: %w", err)
	}
	var existing IdempotencyRecord
	if err := json.Unmarshal(raw, &existing); err != nil {
		return IdempotencyRecord{}, 0, fmt.Errorf("decode idempotency record: %w", err)
	}
	return existing, outcomeFor(existing, fingerprint), nil
}

// Complete saves the final answer for a key still held by the record's claim and keeps it for ttl.
func (s *RedisIdempotencyStore) Complete(
	ctx context.Context,
	key string,
	record IdempotencyRecord,
	ttl time.Duration,
) error {
	raw, err := json.Marshal(record)
	if err != nil {
		return fmt.Errorf("encode idempotency record: %w", err)
	}
	saved, err := completeScript.Run(ctx, s.client, []string{s.prefix + key}, record.Token, raw, ttl.Milliseconds()).Int()
	if err != nil {
		return fmt.Errorf("complete idempotency key: %w", err)
	}
	if saved == 0 {
		return ErrIdempotencyClaimLost
	}
	return nil
}

// Release deletes a key still held by the same claim so the request can be tried again.
func (s *RedisIdempotencyStore) Release(ctx context.Context, key, token string) error {
	if err := releaseScript.Run(ctx, s.client, []string{s.prefix + key}, token).Err(); err != nil && !errors.Is(err, redis.Nil) {
		return fmt.Errorf("release idempotency key: %w", err)
	}
	return nil
}
