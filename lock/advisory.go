// Postgres advisory locks held on one dedicated connection for as long as a function runs. They need no table,
// cost nothing when idle and are freed by Postgres itself if the process dies, so every replica of a service
// can use them to run a job, a scan or an outside call one at a time. A waiter polls and hands its connection
// back between tries, so waiters never starve the holder of the pool. A connection whose unlock fails is thrown
// away rather than handed back to the pool still holding the lock.

package lock

import (
	"context"
	"database/sql/driver"
	"errors"
	"fmt"
	"math/rand/v2"
	"time"

	"github.com/uptrace/bun"
)

// advisoryKeySQL turns a lock name into the 64-bit number Postgres advisory locks use.
const advisoryKeySQL = "hashtextextended(?, 0)"

// advisoryFirstWait and advisoryMaxWait bound how long a waiter sleeps between tries for a busy lock.
const (
	advisoryFirstWait = 5 * time.Millisecond
	advisoryMaxWait   = 250 * time.Millisecond
)

// Advisory waits for the named advisory lock, runs fn while holding it, then frees it.
func Advisory(ctx context.Context, db *bun.DB, name string, fn func(context.Context) error) error {
	wait := advisoryFirstWait
	for {
		ran, err := advisory(ctx, db, name, fn)
		if err != nil || ran {
			return err
		}
		timer := time.NewTimer(wait/2 + rand.N(wait/2+1))
		select {
		case <-ctx.Done():
			timer.Stop()
			return fmt.Errorf("%w: %s: %w", ErrNotAcquired, name, ctx.Err())
		case <-timer.C:
		}
		wait = min(wait*2, advisoryMaxWait)
	}
}

// TryAdvisory runs fn only if the named advisory lock is free right now, and reports whether it ran.
func TryAdvisory(ctx context.Context, db *bun.DB, name string, fn func(context.Context) error) (bool, error) {
	return advisory(ctx, db, name, fn)
}

// AdvisoryXact takes the named advisory lock until the caller's transaction ends; use it inside a transaction.
func AdvisoryXact(ctx context.Context, tx bun.IDB, name string) error {
	if _, err := tx.ExecContext(ctx, "select pg_advisory_xact_lock("+advisoryKeySQL+")", name); err != nil {
		return fmt.Errorf("lock: advisory xact %s: %w", name, err)
	}
	return nil
}

// advisory tries the lock once on its own connection and, if it got it, runs fn and always frees the lock.
func advisory(ctx context.Context, db *bun.DB, name string, fn func(context.Context) error) (ran bool, err error) {
	if name == "" {
		return false, errors.New("lock: advisory name is required")
	}
	conn, err := db.Conn(ctx)
	if err != nil {
		return false, fmt.Errorf("lock: advisory %s: connection: %w", name, err)
	}
	defer func() {
		if closeErr := conn.Close(); closeErr != nil && err == nil {
			err = fmt.Errorf("lock: advisory %s: close: %w", name, closeErr)
		}
	}()
	var acquired bool
	if err = conn.QueryRowContext(ctx, "select pg_try_advisory_lock("+advisoryKeySQL+")", name).Scan(&acquired); err != nil {
		return false, fmt.Errorf("lock: advisory %s: %w", name, err)
	}
	if !acquired {
		return false, nil
	}
	defer func() {
		if unlockErr := unlock(conn, name); unlockErr != nil && err == nil {
			err = unlockErr
		}
	}()
	return true, fn(ctx)
}

// unlock frees the lock even if the caller's context has ended, and discards the connection if that fails.
func unlock(conn bun.Conn, name string) error {
	ctx := context.Background()
	var freed bool
	err := conn.QueryRowContext(ctx, "select pg_advisory_unlock("+advisoryKeySQL+")", name).Scan(&freed)
	if err == nil && freed {
		return nil
	}
	_ = conn.Raw(func(any) error { return driver.ErrBadConn })
	if err != nil {
		return fmt.Errorf("lock: advisory %s: unlock: %w", name, err)
	}
	return fmt.Errorf("%w: %s", ErrLockLost, name)
}
