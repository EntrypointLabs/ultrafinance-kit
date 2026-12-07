package lock

import (
	"context"
	"fmt"
	"time"

	goredis "github.com/redis/go-redis/v9"
)

// releaseScript deletes a lock in Redis only if the stored token matches ours.
var releaseScript = goredis.NewScript(`
if redis.call("GET", KEYS[1]) == ARGV[1] then
	return redis.call("DEL", KEYS[1])
end
return 0
`)

// renewScript extends a lock's expiry in Redis only if the stored token matches ours.
var renewScript = goredis.NewScript(`
if redis.call("GET", KEYS[1]) == ARGV[1] then
	return redis.call("PEXPIRE", KEYS[1], ARGV[2])
end
return 0
`)

// Redis is a locker that stores locks as Redis keys.
type Redis struct {
	client goredis.UniversalClient
	prefix string
}

// NewRedis creates a Redis locker using the given client and options.
func NewRedis(client goredis.UniversalClient, opts ...Option) *Redis {
	o := newOptions(opts)
	return &Redis{client: client, prefix: o.prefix}
}

// Acquire takes the named lock for ttl, or returns ErrNotAcquired if someone else holds it.
func (r *Redis) Acquire(ctx context.Context, key string, ttl time.Duration) (*Lease, error) {
	if err := validate(key, ttl); err != nil {
		return nil, err
	}
	token := newToken()
	ok, err := r.client.SetNX(ctx, r.prefix+key, token, ttl).Result()
	if err != nil {
		return nil, fmt.Errorf("lock: acquire %s: %w", key, err)
	}
	if !ok {
		return nil, fmt.Errorf("%w: %s", ErrNotAcquired, key)
	}
	return &Lease{Key: key, Token: token, ExpiresAt: time.Now().Add(ttl)}, nil
}

// Release gives the lock back, or returns ErrLockLost if we no longer own it.
func (r *Redis) Release(ctx context.Context, lease *Lease) error {
	n, err := releaseScript.Run(ctx, r.client, []string{r.prefix + lease.Key}, lease.Token).Int64()
	if err != nil {
		return fmt.Errorf("lock: release %s: %w", lease.Key, err)
	}
	if n == 0 {
		return fmt.Errorf("%w: %s", ErrLockLost, lease.Key)
	}
	return nil
}

// Renew extends the lock by ttl and updates the lease, or returns ErrLockLost if we no longer own it.
func (r *Redis) Renew(ctx context.Context, lease *Lease, ttl time.Duration) error {
	if err := validate(lease.Key, ttl); err != nil {
		return err
	}
	n, err := renewScript.Run(ctx, r.client, []string{r.prefix + lease.Key}, lease.Token, ttl.Milliseconds()).Int64()
	if err != nil {
		return fmt.Errorf("lock: renew %s: %w", lease.Key, err)
	}
	if n == 0 {
		return fmt.Errorf("%w: %s", ErrLockLost, lease.Key)
	}
	lease.ExpiresAt = time.Now().Add(ttl)
	return nil
}
