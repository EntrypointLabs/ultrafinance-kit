// Counts hits per key in the shared limit_counter table. Hit drops the key's expired row, then adds one with a
// single upsert that starts a window on the first hit, and returns the count with the time left; Take and Fail are
// built on it. Postgres's clock times every window, so replicas agree on when one ends.

package counter

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"math"
	"time"

	"github.com/uptrace/bun"
)

// dropExpiredSQL removes one key's row once its window has ended.
const dropExpiredSQL = `DELETE FROM limit_counter
WHERE key = ? AND expires_at <= now()`

// hitSQL counts one hit for a key, starting its window when it has no row yet.
const hitSQL = `INSERT INTO limit_counter AS c (key, hits, expires_at)
VALUES (?, 1, now() + ? * interval '1 millisecond')
ON CONFLICT (key) DO UPDATE SET hits = c.hits + 1
RETURNING c.hits, c.expires_at, now()`

// readSQL returns a key's hits and window end while its window is open.
const readSQL = `SELECT hits, expires_at, now()
FROM limit_counter
WHERE key = ? AND expires_at > now()`

// sweepSQL removes every row whose window has ended.
const sweepSQL = `DELETE FROM limit_counter
WHERE expires_at <= now()`

// Postgres counts hits per key inside a window in the limit_counter table.
type Postgres struct {
	db     bun.IDB
	prefix string
}

// NewPostgres returns a counter on db that keeps every key under prefix.
func NewPostgres(db bun.IDB, prefix string) *Postgres {
	return &Postgres{db: db, prefix: prefix}
}

// Hit counts one hit for key inside a window of the given length and returns the count and the time left in it.
func (p *Postgres) Hit(ctx context.Context, key string, window time.Duration) (int, time.Duration, error) {
	key = p.prefix + key
	if _, err := p.db.ExecContext(ctx, dropExpiredSQL, key); err != nil {
		return 0, 0, fmt.Errorf("counter: drop expired: %w", err)
	}
	var hits int
	var until, now time.Time
	if err := p.db.QueryRowContext(ctx, hitSQL, key, window.Milliseconds()).Scan(&hits, &until, &now); err != nil {
		return 0, 0, fmt.Errorf("counter: hit: %w", err)
	}
	return hits, until.Sub(now), nil
}

// Fail adds one failure for key and returns the count in its window and the time left in it.
func (p *Postgres) Fail(ctx context.Context, key string, window time.Duration) (int, time.Duration, error) {
	return p.Hit(ctx, key, window)
}

// Failures returns the count of failures for key in its window and the time left in it.
func (p *Postgres) Failures(ctx context.Context, key string) (int, time.Duration, error) {
	var hits int
	var until, now time.Time
	err := p.db.QueryRowContext(ctx, readSQL, p.prefix+key).Scan(&hits, &until, &now)
	if errors.Is(err, sql.ErrNoRows) {
		return 0, 0, nil
	}
	if err != nil {
		return 0, 0, fmt.Errorf("counter: read: %w", err)
	}
	return hits, until.Sub(now), nil
}

// Take uses one request of key's allowance of rps per second with bursts of burst, or returns how long to wait.
func (p *Postgres) Take(ctx context.Context, key string, rps float64, burst int) (time.Duration, error) {
	window, most, err := fixedWindow(rps, burst)
	if err != nil {
		return 0, err
	}
	hits, left, err := p.Hit(ctx, key, window)
	if err != nil {
		return 0, err
	}
	if hits <= most {
		return 0, nil
	}
	return max(left, time.Millisecond), nil
}

// Sweep deletes every row whose window has ended.
func (p *Postgres) Sweep(ctx context.Context) error {
	if _, err := p.db.ExecContext(ctx, sweepSQL); err != nil {
		return fmt.Errorf("counter: sweep: %w", err)
	}
	return nil
}

// fixedWindow turns rps with bursts of burst into a window of burst/rps seconds, at least one, and the hits it admits.
func fixedWindow(rps float64, burst int) (time.Duration, int, error) {
	if rps <= 0 || burst < 1 {
		return 0, 0, errors.New("counter: rps must be positive and burst at least 1")
	}
	window := time.Duration(float64(burst) / rps * float64(time.Second))
	if window >= time.Second {
		return window, burst, nil
	}
	return time.Second, max(burst, int(math.Ceil(rps))), nil
}
