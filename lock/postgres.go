package lock

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"time"

	"github.com/uptrace/bun"
)

// Migration creates the table that stores Postgres locks if it does not exist yet.
const Migration = `CREATE TABLE IF NOT EXISTS kit_locks (
	key        text        PRIMARY KEY,
	token      text        NOT NULL,
	expires_at timestamptz NOT NULL
)`

// acquireSQL takes a lock if it is free or its previous holder's time has run out.
const acquireSQL = `INSERT INTO kit_locks AS l (key, token, expires_at)
VALUES (?, ?, now() + ? * interval '1 millisecond')
ON CONFLICT (key) DO UPDATE
SET token = excluded.token, expires_at = excluded.expires_at
WHERE l.expires_at < now()
RETURNING l.expires_at`

// releaseSQL removes a lock only if the token shows we own it.
const releaseSQL = `DELETE FROM kit_locks
WHERE key = ? AND token = ?`

// renewSQL pushes back a lock's expiry only if we still own it and it has not expired.
const renewSQL = `UPDATE kit_locks
SET expires_at = now() + ? * interval '1 millisecond'
WHERE key = ? AND token = ? AND expires_at > now()
RETURNING expires_at`

// Postgres is a locker that stores locks in a Postgres table.
type Postgres struct {
	db     *bun.DB
	prefix string
}

// New creates a Postgres locker using the given database and options.
func New(db *bun.DB, opts ...Option) *Postgres {
	o := newOptions(opts)
	return &Postgres{db: db, prefix: o.prefix}
}

// EnsureSchema creates the lock table if it is missing.
func (p *Postgres) EnsureSchema(ctx context.Context) error {
	if _, err := p.db.ExecContext(ctx, Migration); err != nil {
		return fmt.Errorf("lock: ensure schema: %w", err)
	}
	return nil
}

// Acquire takes the named lock for ttl, or returns ErrNotAcquired if someone else holds it.
func (p *Postgres) Acquire(ctx context.Context, key string, ttl time.Duration) (*Lease, error) {
	if err := validate(key, ttl); err != nil {
		return nil, err
	}
	token := newToken()
	var expiresAt time.Time
	err := p.db.NewRaw(acquireSQL, p.prefix+key, token, ttl.Milliseconds()).Scan(ctx, &expiresAt)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, fmt.Errorf("%w: %s", ErrNotAcquired, key)
	}
	if err != nil {
		return nil, fmt.Errorf("lock: acquire %s: %w", key, err)
	}
	return &Lease{Key: key, Token: token, ExpiresAt: expiresAt}, nil
}

// Release gives the lock back, or returns ErrLockLost if we no longer own it.
func (p *Postgres) Release(ctx context.Context, lease *Lease) error {
	res, err := p.db.NewRaw(releaseSQL, p.prefix+lease.Key, lease.Token).Exec(ctx)
	if err != nil {
		return fmt.Errorf("lock: release %s: %w", lease.Key, err)
	}
	n, err := res.RowsAffected()
	if err != nil {
		return fmt.Errorf("lock: release %s: %w", lease.Key, err)
	}
	if n == 0 {
		return fmt.Errorf("%w: %s", ErrLockLost, lease.Key)
	}
	return nil
}

// Renew extends the lock by ttl and updates the lease, or returns ErrLockLost if we no longer own it.
func (p *Postgres) Renew(ctx context.Context, lease *Lease, ttl time.Duration) error {
	if err := validate(lease.Key, ttl); err != nil {
		return err
	}
	var expiresAt time.Time
	err := p.db.NewRaw(renewSQL, ttl.Milliseconds(), p.prefix+lease.Key, lease.Token).Scan(ctx, &expiresAt)
	if errors.Is(err, sql.ErrNoRows) {
		return fmt.Errorf("%w: %s", ErrLockLost, lease.Key)
	}
	if err != nil {
		return fmt.Errorf("lock: renew %s: %w", lease.Key, err)
	}
	lease.ExpiresAt = expiresAt
	return nil
}
