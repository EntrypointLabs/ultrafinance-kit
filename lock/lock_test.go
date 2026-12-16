package lock

import (
	"context"
	"crypto/rand"
	"database/sql"
	"errors"
	"os"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/alicebob/miniredis/v2"
	goredis "github.com/redis/go-redis/v9"
	"github.com/uptrace/bun"
	"github.com/uptrace/bun/dialect/pgdialect"
	"github.com/uptrace/bun/driver/pgdriver"
)

// newTestRedis starts a fake Redis server and returns a Redis locker connected to it.
func newTestRedis(t *testing.T) (*Redis, *miniredis.Miniredis) {
	t.Helper()
	mr := miniredis.RunT(t)
	client := goredis.NewClient(&goredis.Options{Addr: mr.Addr()})
	t.Cleanup(func() { _ = client.Close() })
	return NewRedis(client), mr
}

// newOfflineDB returns a database handle that points nowhere, for tests that never connect.
func newOfflineDB(t *testing.T) *bun.DB {
	t.Helper()
	sqldb := sql.OpenDB(pgdriver.NewConnector(pgdriver.WithAddr("127.0.0.1:1"), pgdriver.WithUser("test")))
	db := bun.NewDB(sqldb, pgdialect.New())
	t.Cleanup(func() { _ = db.Close() })
	return db
}

// newIntegrationPostgres connects to the test database from POSTGRES_TEST_DSN and prepares the lock table, or skips the test.
func newIntegrationPostgres(t *testing.T) *Postgres {
	t.Helper()
	dsn := os.Getenv("POSTGRES_TEST_DSN")
	if dsn == "" {
		t.Skip("POSTGRES_TEST_DSN not set")
	}
	db := bun.NewDB(sql.OpenDB(pgdriver.NewConnector(pgdriver.WithDSN(dsn))), pgdialect.New())
	t.Cleanup(func() { _ = db.Close() })
	l := New(db, WithKeyPrefix("test:"+rand.Text()+":"))
	if err := l.EnsureSchema(t.Context()); err != nil {
		t.Fatalf("EnsureSchema: %v", err)
	}
	return l
}

// countingLocker wraps a locker and counts how many times the lock is renewed.
type countingLocker struct {
	Locker
	renews atomic.Int32
}

// Renew counts the call and then renews the lock with the wrapped locker.
func (c *countingLocker) Renew(ctx context.Context, lease *Lease, ttl time.Duration) error {
	c.renews.Add(1)
	return c.Locker.Renew(ctx, lease, ttl)
}

// TestEndToEnd runs the Postgres locker against a real database, covering contention, ownership, renewal, expiry and WithLock.
func TestEndToEnd(t *testing.T) {
	t.Run("acquire contention release", func(t *testing.T) {
		l := newIntegrationPostgres(t)
		ctx := t.Context()
		lease, err := l.Acquire(ctx, "job", 5*time.Second)
		if err != nil {
			t.Fatalf("Acquire: %v", err)
		}
		if _, err := l.Acquire(ctx, "job", 5*time.Second); !errors.Is(err, ErrNotAcquired) {
			t.Fatalf("second Acquire err = %v", err)
		}
		if err := l.Release(ctx, &Lease{Key: "job", Token: "impostor"}); !errors.Is(err, ErrLockLost) {
			t.Fatalf("impostor Release err = %v", err)
		}
		if err := l.Release(ctx, lease); err != nil {
			t.Fatalf("Release: %v", err)
		}
		again, err := l.Acquire(ctx, "job", 5*time.Second)
		if err != nil {
			t.Fatalf("Acquire after release: %v", err)
		}
		if err := l.Release(ctx, again); err != nil {
			t.Fatalf("Release: %v", err)
		}
	})
	t.Run("renew and expiry", func(t *testing.T) {
		l := newIntegrationPostgres(t)
		ctx := t.Context()
		lease, err := l.Acquire(ctx, "job", 200*time.Millisecond)
		if err != nil {
			t.Fatalf("Acquire: %v", err)
		}
		before := lease.ExpiresAt
		if err := l.Renew(ctx, lease, time.Second); err != nil {
			t.Fatalf("Renew: %v", err)
		}
		if !lease.ExpiresAt.After(before) {
			t.Fatal("expiry not extended")
		}
		if err := l.Renew(ctx, &Lease{Key: "job", Token: "impostor"}, time.Second); !errors.Is(err, ErrLockLost) {
			t.Fatalf("impostor Renew err = %v", err)
		}

		short, err := l.Acquire(ctx, "short", 50*time.Millisecond)
		if err != nil {
			t.Fatalf("Acquire short: %v", err)
		}
		time.Sleep(150 * time.Millisecond)
		if err := l.Renew(ctx, short, time.Second); !errors.Is(err, ErrLockLost) {
			t.Fatalf("Renew after expiry err = %v", err)
		}
		taken, err := l.Acquire(ctx, "short", time.Second)
		if err != nil {
			t.Fatalf("Acquire expired lock: %v", err)
		}
		if err := l.Release(ctx, short); !errors.Is(err, ErrLockLost) {
			t.Fatalf("stale Release err = %v", err)
		}
		if err := l.Release(ctx, taken); err != nil {
			t.Fatalf("Release: %v", err)
		}
		if err := l.Release(ctx, lease); err != nil {
			t.Fatalf("Release: %v", err)
		}
	})
	t.Run("with lock", func(t *testing.T) {
		l := newIntegrationPostgres(t)
		ran := false
		err := WithLock(t.Context(), l, "job", 150*time.Millisecond, func(ctx context.Context) error {
			time.Sleep(400 * time.Millisecond)
			ran = true
			return ctx.Err()
		})
		if err != nil || !ran {
			t.Fatalf("WithLock: ran=%v err=%v", ran, err)
		}
		acquired, err := TryWithLock(t.Context(), l, "job", time.Second, func(context.Context) error { return nil })
		if err != nil || !acquired {
			t.Fatalf("TryWithLock after release: acquired=%v err=%v", acquired, err)
		}
	})
}

// TestValidation checks that an empty name or zero expiry is rejected, and for Postgres before any database call.
func TestValidation(t *testing.T) {
	t.Parallel()
	t.Run("redis", func(t *testing.T) {
		t.Parallel()
		l, _ := newTestRedis(t)
		if _, err := l.Acquire(t.Context(), "", time.Second); err == nil {
			t.Fatal("expected error for empty key")
		}
		if _, err := l.Acquire(t.Context(), "job", 0); err == nil {
			t.Fatal("expected error for zero ttl")
		}
	})
	t.Run("postgres", func(t *testing.T) {
		t.Parallel()
		l := New(newOfflineDB(t))
		if _, err := l.Acquire(t.Context(), "", time.Second); err == nil || strings.Contains(err.Error(), "dial") {
			t.Fatalf("err = %v", err)
		}
		if err := l.Renew(t.Context(), &Lease{Key: "job"}, 0); err == nil || strings.Contains(err.Error(), "dial") {
			t.Fatalf("err = %v", err)
		}
	})
}

// TestPostgresSQL checks that each lock query and the lock table are built with the right values and guards.
func TestPostgresSQL(t *testing.T) {
	t.Parallel()
	db := newOfflineDB(t)
	tests := []struct {
		name  string
		query string
		args  []any
		want  []string
	}{
		{
			name:  "acquire",
			query: acquireSQL,
			args:  []any{"lock:job", "tok'en", (1500 * time.Millisecond).Milliseconds()},
			want: []string{
				"VALUES ('lock:job', 'tok''en', now() + 1500 * interval '1 millisecond')",
				"ON CONFLICT (key) DO UPDATE",
				"WHERE l.expires_at < now()",
				"RETURNING l.expires_at",
			},
		},
		{
			name:  "release",
			query: releaseSQL,
			args:  []any{"lock:job", "tok"},
			want:  []string{"DELETE FROM kit_locks", "WHERE key = 'lock:job' AND token = 'tok'"},
		},
		{
			name:  "renew",
			query: renewSQL,
			args:  []any{int64(250), "lock:job", "tok"},
			want: []string{
				"SET expires_at = now() + 250 * interval '1 millisecond'",
				"WHERE key = 'lock:job' AND token = 'tok' AND expires_at > now()",
			},
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			got := db.NewRaw(tt.query, tt.args...).String()
			for _, want := range tt.want {
				if !strings.Contains(got, want) {
					t.Fatalf("formatted query missing %q:\n%s", want, got)
				}
			}
		})
	}
	t.Run("migration", func(t *testing.T) {
		t.Parallel()
		for _, want := range []string{"kit_locks", "key        text        PRIMARY KEY", "token      text        NOT NULL", "expires_at timestamptz NOT NULL"} {
			if !strings.Contains(Migration, want) {
				t.Fatalf("Migration missing %q", want)
			}
		}
	})
}

// TestRedisLocker checks taking, contending for, owning, renewing and expiring a Redis lock.
func TestRedisLocker(t *testing.T) {
	t.Parallel()
	t.Run("acquire", func(t *testing.T) {
		t.Parallel()
		l, mr := newTestRedis(t)
		lease, err := l.Acquire(t.Context(), "job", time.Second)
		if err != nil {
			t.Fatalf("Acquire: %v", err)
		}
		if len(lease.Token) < 26 {
			t.Fatalf("token too short: %q", lease.Token)
		}
		got, err := mr.Get("lock:job")
		if err != nil || got != lease.Token {
			t.Fatalf("stored token = %q, %v", got, err)
		}
		if ttl := mr.TTL("lock:job"); ttl != time.Second {
			t.Fatalf("ttl = %s", ttl)
		}
	})
	t.Run("contention", func(t *testing.T) {
		t.Parallel()
		l, _ := newTestRedis(t)
		if _, err := l.Acquire(t.Context(), "job", time.Second); err != nil {
			t.Fatalf("Acquire: %v", err)
		}
		if _, err := l.Acquire(t.Context(), "job", time.Second); !errors.Is(err, ErrNotAcquired) {
			t.Fatalf("second Acquire err = %v", err)
		}
	})
	t.Run("non-owner rejected", func(t *testing.T) {
		t.Parallel()
		l, mr := newTestRedis(t)
		lease, err := l.Acquire(t.Context(), "job", time.Second)
		if err != nil {
			t.Fatalf("Acquire: %v", err)
		}
		impostor := &Lease{Key: "job", Token: "not-the-token"}
		if err := l.Release(t.Context(), impostor); !errors.Is(err, ErrLockLost) {
			t.Fatalf("impostor Release err = %v", err)
		}
		if !mr.Exists("lock:job") {
			t.Fatal("lock released by non-owner")
		}
		if err := l.Renew(t.Context(), impostor, time.Second); !errors.Is(err, ErrLockLost) {
			t.Fatalf("impostor Renew err = %v", err)
		}
		if err := l.Release(t.Context(), lease); err != nil {
			t.Fatalf("owner Release: %v", err)
		}
		if mr.Exists("lock:job") {
			t.Fatal("lock still held after owner release")
		}
		if err := l.Release(t.Context(), lease); !errors.Is(err, ErrLockLost) {
			t.Fatalf("double Release err = %v", err)
		}
	})
	t.Run("renew", func(t *testing.T) {
		t.Parallel()
		l, mr := newTestRedis(t)
		lease, err := l.Acquire(t.Context(), "job", time.Second)
		if err != nil {
			t.Fatalf("Acquire: %v", err)
		}
		before := lease.ExpiresAt
		if err := l.Renew(t.Context(), lease, 5*time.Second); err != nil {
			t.Fatalf("Renew: %v", err)
		}
		if ttl := mr.TTL("lock:job"); ttl != 5*time.Second {
			t.Fatalf("ttl after renew = %s", ttl)
		}
		if !lease.ExpiresAt.After(before) {
			t.Fatal("lease expiry not extended")
		}
	})
	t.Run("expiry", func(t *testing.T) {
		t.Parallel()
		l, mr := newTestRedis(t)
		stale, err := l.Acquire(t.Context(), "job", time.Second)
		if err != nil {
			t.Fatalf("Acquire: %v", err)
		}
		mr.FastForward(2 * time.Second)
		fresh, err := l.Acquire(t.Context(), "job", time.Second)
		if err != nil {
			t.Fatalf("Acquire after expiry: %v", err)
		}
		if err := l.Renew(t.Context(), stale, time.Second); !errors.Is(err, ErrLockLost) {
			t.Fatalf("stale Renew err = %v", err)
		}
		if err := l.Release(t.Context(), stale); !errors.Is(err, ErrLockLost) {
			t.Fatalf("stale Release err = %v", err)
		}
		if err := l.Release(t.Context(), fresh); err != nil {
			t.Fatalf("fresh Release: %v", err)
		}
	})
}

// flakyLocker wraps a locker whose next renewals fail as if the store briefly could not be reached.
type flakyLocker struct {
	Locker
	failures atomic.Int32
}

// Renew fails while failures are left, then renews the lock with the wrapped locker.
func (f *flakyLocker) Renew(ctx context.Context, lease *Lease, ttl time.Duration) error {
	if f.failures.Add(-1) >= 0 {
		return errors.New("connection reset")
	}
	return f.Locker.Renew(ctx, lease, ttl)
}

// TestWithLock checks that WithLock runs work under the lock, waits, gives up, keeps the lock alive, retries a failed renewal and stops when the lock is lost.
func TestWithLock(t *testing.T) {
	t.Parallel()
	t.Run("runs and releases", func(t *testing.T) {
		t.Parallel()
		l, mr := newTestRedis(t)
		ran := false
		err := WithLock(t.Context(), l, "job", time.Second, func(context.Context) error {
			ran = mr.Exists("lock:job")
			return nil
		})
		if err != nil || !ran {
			t.Fatalf("WithLock: ran=%v err=%v", ran, err)
		}
		if mr.Exists("lock:job") {
			t.Fatal("lock not released")
		}
	})
	t.Run("returns fn error", func(t *testing.T) {
		t.Parallel()
		l, mr := newTestRedis(t)
		boom := errors.New("boom")
		err := WithLock(t.Context(), l, "job", time.Second, func(context.Context) error { return boom })
		if !errors.Is(err, boom) {
			t.Fatalf("err = %v", err)
		}
		if mr.Exists("lock:job") {
			t.Fatal("lock not released after fn error")
		}
	})
	t.Run("waits for holder", func(t *testing.T) {
		t.Parallel()
		l, _ := newTestRedis(t)
		held, err := l.Acquire(t.Context(), "job", 5*time.Second)
		if err != nil {
			t.Fatalf("Acquire: %v", err)
		}
		go func() {
			time.Sleep(100 * time.Millisecond)
			_ = l.Release(context.Background(), held)
		}()
		ran := false
		err = WithLock(t.Context(), l, "job", time.Second, func(context.Context) error {
			ran = true
			return nil
		})
		if err != nil || !ran {
			t.Fatalf("WithLock: ran=%v err=%v", ran, err)
		}
	})
	t.Run("gives up when context ends", func(t *testing.T) {
		t.Parallel()
		l, _ := newTestRedis(t)
		if _, err := l.Acquire(t.Context(), "job", 5*time.Second); err != nil {
			t.Fatalf("Acquire: %v", err)
		}
		ctx, cancel := context.WithTimeout(t.Context(), 150*time.Millisecond)
		defer cancel()
		err := WithLock(ctx, l, "job", time.Second, func(context.Context) error {
			t.Error("fn must not run")
			return nil
		})
		if !errors.Is(err, ErrNotAcquired) || !errors.Is(err, context.DeadlineExceeded) {
			t.Fatalf("err = %v", err)
		}
	})
	t.Run("auto renews", func(t *testing.T) {
		t.Parallel()
		base, mr := newTestRedis(t)
		l := &countingLocker{Locker: base}
		const ttl = 90 * time.Millisecond
		err := WithLock(t.Context(), l, "job", ttl, func(ctx context.Context) error {
			deadline := time.After(2 * time.Second)
			for l.renews.Load() < 3 {
				select {
				case <-deadline:
					return errors.New("no renewals observed")
				case <-ctx.Done():
					return context.Cause(ctx)
				case <-time.After(10 * time.Millisecond):
				}
			}
			if ttl := mr.TTL("lock:job"); ttl <= 0 {
				return errors.New("lock has no ttl while held")
			}
			return nil
		})
		if err != nil {
			t.Fatalf("WithLock: %v", err)
		}
		if mr.Exists("lock:job") {
			t.Fatal("lock not released")
		}
	})
	t.Run("retries a failed renewal", func(t *testing.T) {
		t.Parallel()
		base, mr := newTestRedis(t)
		l := &flakyLocker{Locker: base}
		l.failures.Store(2)
		err := WithLock(t.Context(), l, "job", 600*time.Millisecond, func(ctx context.Context) error {
			select {
			case <-ctx.Done():
				return context.Cause(ctx)
			case <-time.After(700 * time.Millisecond):
				return nil
			}
		})
		if err != nil {
			t.Fatalf("WithLock: %v", err)
		}
		if l.failures.Load() > 0 {
			t.Fatal("the failing renewals were never tried")
		}
		if mr.Exists("lock:job") {
			t.Fatal("lock not released")
		}
	})
	t.Run("cancels on lost lock", func(t *testing.T) {
		t.Parallel()
		l, mr := newTestRedis(t)
		err := WithLock(t.Context(), l, "job", 60*time.Millisecond, func(ctx context.Context) error {
			if err := mr.Set("lock:job", "stolen"); err != nil {
				return err
			}
			select {
			case <-ctx.Done():
				return context.Cause(ctx)
			case <-time.After(2 * time.Second):
				return errors.New("fn context not cancelled")
			}
		})
		if !errors.Is(err, ErrLockLost) {
			t.Fatalf("err = %v", err)
		}
		got, _ := mr.Get("lock:job")
		if got != "stolen" {
			t.Fatalf("new owner's lock was touched: %q", got)
		}
	})
}

// TestTryWithLock checks that a held lock is skipped and that a connection failure is an error, not a busy lock.
func TestTryWithLock(t *testing.T) {
	t.Parallel()
	t.Run("skips held lock", func(t *testing.T) {
		t.Parallel()
		l, _ := newTestRedis(t)
		acquired, err := TryWithLock(t.Context(), l, "job", time.Second, func(ctx context.Context) error {
			inner, err := TryWithLock(ctx, l, "job", time.Second, func(context.Context) error {
				t.Error("nested fn must not run")
				return nil
			})
			if err != nil {
				return err
			}
			if inner {
				return errors.New("nested TryWithLock acquired a held lock")
			}
			return nil
		})
		if err != nil || !acquired {
			t.Fatalf("TryWithLock: acquired=%v err=%v", acquired, err)
		}
	})
	t.Run("propagates errors", func(t *testing.T) {
		t.Parallel()
		l, mr := newTestRedis(t)
		mr.Close()
		acquired, err := TryWithLock(t.Context(), l, "job", time.Second, func(context.Context) error { return nil })
		if acquired || err == nil || errors.Is(err, ErrNotAcquired) {
			t.Fatalf("acquired=%v err=%v", acquired, err)
		}
	})
}

// TestAdvisory runs one job from five replicas at once and proves the lock lets exactly one in at a time.
func TestAdvisory(t *testing.T) {
	db := newIntegrationPostgres(t).db
	name := "advisory-test:" + rand.Text()
	t.Run("try lets one replica in", func(t *testing.T) {
		var ran atomic.Int32
		release := make(chan struct{})
		entered := make(chan struct{})
		go func() {
			_, _ = TryAdvisory(t.Context(), db, name, func(context.Context) error {
				ran.Add(1)
				close(entered)
				<-release
				return nil
			})
		}()
		<-entered
		for range 4 {
			ok, err := TryAdvisory(t.Context(), db, name, func(context.Context) error {
				ran.Add(1)
				return nil
			})
			if ok || err != nil {
				t.Fatalf("second replica got in: ok=%v err=%v", ok, err)
			}
		}
		close(release)
		if ran.Load() != 1 {
			t.Fatalf("ran=%d", ran.Load())
		}
	})
	t.Run("wait serialises replicas", func(t *testing.T) {
		var inside, most atomic.Int32
		done := make(chan error, 5)
		for range 5 {
			go func() {
				done <- Advisory(t.Context(), db, name, func(context.Context) error {
					now := inside.Add(1)
					if now > most.Load() {
						most.Store(now)
					}
					time.Sleep(20 * time.Millisecond)
					inside.Add(-1)
					return nil
				})
			}()
		}
		for range 5 {
			if err := <-done; err != nil {
				t.Fatalf("Advisory: %v", err)
			}
		}
		if most.Load() != 1 {
			t.Fatalf("%d replicas held the lock at once", most.Load())
		}
	})
	t.Run("waiters do not starve the holder of connections", func(t *testing.T) {
		small := bun.NewDB(sql.OpenDB(pgdriver.NewConnector(pgdriver.WithDSN(os.Getenv("POSTGRES_TEST_DSN")))), pgdialect.New())
		t.Cleanup(func() { _ = small.Close() })
		small.SetMaxOpenConns(2)
		ctx, cancel := context.WithTimeout(t.Context(), 15*time.Second)
		defer cancel()
		done := make(chan error, 6)
		for range 6 {
			go func() {
				done <- Advisory(ctx, small, name, func(ctx context.Context) error {
					time.Sleep(10 * time.Millisecond)
					_, err := small.ExecContext(ctx, "select 1")
					return err
				})
			}()
		}
		for range 6 {
			if err := <-done; err != nil {
				t.Fatalf("Advisory with a small pool: %v", err)
			}
		}
	})
	t.Run("xact lock holds until commit", func(t *testing.T) {
		tx, err := db.BeginTx(t.Context(), nil)
		if err != nil {
			t.Fatalf("begin: %v", err)
		}
		if err := AdvisoryXact(t.Context(), tx, name); err != nil {
			t.Fatalf("AdvisoryXact: %v", err)
		}
		ok, err := TryAdvisory(t.Context(), db, name, func(context.Context) error { return nil })
		if ok || err != nil {
			t.Fatalf("lock was free inside the transaction: ok=%v err=%v", ok, err)
		}
		if err := tx.Commit(); err != nil {
			t.Fatalf("commit: %v", err)
		}
		ok, err = TryAdvisory(t.Context(), db, name, func(context.Context) error { return nil })
		if !ok || err != nil {
			t.Fatalf("lock not freed by commit: ok=%v err=%v", ok, err)
		}
	})
}
