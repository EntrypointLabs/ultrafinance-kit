// Package lock lets replicas of a service take turns on a job, through Postgres advisory locks or a leased lock on
// Postgres or Redis that WithLock and TryWithLock hold while a function runs.
package lock

import (
	"context"
	"crypto/rand"
	"errors"
	"fmt"
	mathrand "math/rand/v2"
	"time"
)

var (
	ErrNotAcquired = errors.New("lock: not acquired")
	ErrLockLost    = errors.New("lock: lease lost")
)

// These are the limits and defaults that control lock timing and key names.
const (
	minTTL             = time.Millisecond
	minBackoff         = 25 * time.Millisecond
	maxBackoff         = time.Second
	defaultPrefix      = "lock:"
	renewDivisor       = 3
	renewMarginDivisor = 10
)

// Locker can take, give back and extend a named lock.
type Locker interface {
	Acquire(ctx context.Context, key string, ttl time.Duration) (*Lease, error)
	Release(ctx context.Context, lease *Lease) error
	Renew(ctx context.Context, lease *Lease, ttl time.Duration) error
}

// Lease is proof that we hold a lock, with its name, secret token and expiry time.
type Lease struct {
	Key       string
	Token     string
	ExpiresAt time.Time
}

// options holds the optional settings for a locker.
type options struct {
	prefix string
}

// Option changes one optional setting for a locker.
type Option func(*options)

// WithKeyPrefix sets the text put in front of every lock name when it is stored.
func WithKeyPrefix(prefix string) Option {
	return func(o *options) {
		o.prefix = prefix
	}
}

// newOptions starts from the default settings and applies each given option.
func newOptions(opts []Option) options {
	o := options{prefix: defaultPrefix}
	for _, opt := range opts {
		opt(&o)
	}
	return o
}

// validate checks that a lock has a name and a long enough expiry time.
func validate(key string, ttl time.Duration) error {
	if key == "" {
		return errors.New("lock: key is required")
	}
	if ttl < minTTL {
		return fmt.Errorf("lock: ttl %s is below the minimum of %s", ttl, minTTL)
	}
	return nil
}

// newToken makes a random secret that proves who owns a lock.
func newToken() string {
	return rand.Text()
}

// WithLock waits until it gets the lock, runs fn while keeping the lock alive, then gives it back.
func WithLock(ctx context.Context, l Locker, key string, ttl time.Duration, fn func(context.Context) error) error {
	lease, err := acquireWithRetry(ctx, l, key, ttl)
	if err != nil {
		return err
	}
	return runHeld(ctx, l, lease, ttl, fn)
}

// TryWithLock runs fn only if the lock is free right now, and reports whether it ran.
func TryWithLock(ctx context.Context, l Locker, key string, ttl time.Duration, fn func(context.Context) error) (bool, error) {
	lease, err := l.Acquire(ctx, key, ttl)
	if errors.Is(err, ErrNotAcquired) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	return true, runHeld(ctx, l, lease, ttl, fn)
}

// acquireWithRetry keeps trying to take the lock, waiting a little longer each time, until it succeeds or the context ends.
func acquireWithRetry(ctx context.Context, l Locker, key string, ttl time.Duration) (*Lease, error) {
	backoff := minBackoff
	for {
		lease, err := l.Acquire(ctx, key, ttl)
		if err == nil {
			return lease, nil
		}
		if !errors.Is(err, ErrNotAcquired) {
			return nil, err
		}
		timer := time.NewTimer(jitter(backoff))
		select {
		case <-ctx.Done():
			timer.Stop()
			return nil, fmt.Errorf("%w: %s: %w", ErrNotAcquired, key, context.Cause(ctx))
		case <-timer.C:
		}
		backoff = min(backoff*2, maxBackoff)
	}
}

// jitter picks a random wait between half of d and d so retries do not all happen at once.
func jitter(d time.Duration) time.Duration {
	half := d / 2
	return half + mathrand.N(half+1)
}

// runHeld runs fn while renewing the lock in the background, then releases the lock and returns any errors.
func runHeld(ctx context.Context, l Locker, lease *Lease, ttl time.Duration, fn func(context.Context) error) error {
	runCtx, cancel := context.WithCancelCause(ctx)
	defer cancel(nil)

	lost := make(chan error, 1)
	go func() {
		lost <- keepAlive(runCtx, l, lease, ttl, cancel)
	}()

	fnErr := fn(runCtx)
	cancel(nil)
	if err := <-lost; err != nil {
		return errors.Join(fnErr, err)
	}

	releaseCtx, cancelRelease := context.WithTimeout(context.WithoutCancel(ctx), ttl)
	defer cancelRelease()
	return errors.Join(fnErr, l.Release(releaseCtx, lease))
}

// keepAlive extends the lock on a regular timer and stops the work if the lock is lost or cannot be renewed in time.
func keepAlive(ctx context.Context, l Locker, lease *Lease, ttl time.Duration, cancel context.CancelCauseFunc) error {
	ticker := time.NewTicker(ttl / renewDivisor)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return nil
		case <-ticker.C:
			err := renew(ctx, l, lease, ttl)
			if err == nil {
				continue
			}
			if ctx.Err() != nil {
				return nil
			}
			if !errors.Is(err, ErrLockLost) {
				err = fmt.Errorf("%w: %s: %w", ErrLockLost, lease.Key, err)
			}
			cancel(err)
			return err
		}
	}
}

// renew extends the lease, retrying failures other than a lost lock until too little of the lease is left to wait again.
func renew(ctx context.Context, l Locker, lease *Lease, ttl time.Duration) error {
	backoff := minBackoff
	for {
		err := l.Renew(ctx, lease, ttl)
		if err == nil || errors.Is(err, ErrLockLost) || ctx.Err() != nil {
			return err
		}
		wait := jitter(backoff)
		if time.Until(lease.ExpiresAt)-wait < ttl/renewMarginDivisor {
			return err
		}
		timer := time.NewTimer(wait)
		select {
		case <-ctx.Done():
			timer.Stop()
			return err
		case <-timer.C:
		}
		backoff = min(backoff*2, maxBackoff)
	}
}
