// Checks the rate limit window maths without a database, and with POSTGRES_TEST_DSN set proves on a throwaway
// limit_counter table that: Redis is used while it is up and Postgres stays empty; with Redis down the limit and the
// lockout are enforced from Postgres across two replicas, health reads degraded and the outage is logged once; and
// with both down every request is refused rather than let through; a caller that hung up never marks Redis down.

package counter

import (
	"context"
	"crypto/rand"
	"database/sql"
	"net/http"
	"net/http/httptest"
	"os"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/alicebob/miniredis/v2"
	"github.com/gin-gonic/gin"
	"github.com/redis/go-redis/v9"
	"github.com/stretchr/testify/require"
	"github.com/uptrace/bun"
	"github.com/uptrace/bun/dialect/pgdialect"
	"github.com/uptrace/bun/driver/pgdriver"
	"go.uber.org/zap"
	"go.uber.org/zap/zapcore"
	"go.uber.org/zap/zaptest/observer"

	"github.com/EntrypointLabs/ultrafinance-kit/middleware"
)

// init puts Gin into test mode so tests do not print debug output.
func init() {
	gin.SetMode(gin.TestMode)
}

// TestFixedWindow checks a limit becomes a window of burst/rps seconds admitting burst hits, and never a window under a second.
func TestFixedWindow(t *testing.T) {
	window, most, err := fixedWindow(0.2, 10)
	require.NoError(t, err)
	require.Equal(t, 50*time.Second, window)
	require.Equal(t, 10, most)
	window, most, err = fixedWindow(100, 5)
	require.NoError(t, err)
	require.Equal(t, time.Second, window)
	require.Equal(t, 100, most)
	_, _, err = fixedWindow(0, 1)
	require.Error(t, err)
}

// testDB creates a throwaway schema holding a limit_counter table and returns a handle that uses it.
func testDB(t *testing.T) *bun.DB {
	t.Helper()
	dsn := os.Getenv("POSTGRES_TEST_DSN")
	if dsn == "" {
		t.Skip("POSTGRES_TEST_DSN not set")
	}
	schema := "counter_" + strings.ToLower(rand.Text())
	admin := bun.NewDB(sql.OpenDB(pgdriver.NewConnector(pgdriver.WithDSN(dsn))), pgdialect.New())
	t.Cleanup(func() {
		_, _ = admin.ExecContext(context.Background(), "drop schema if exists "+schema+" cascade")
		_ = admin.Close()
	})
	_, err := admin.ExecContext(t.Context(), "create schema "+schema+`;
create table `+schema+`.limit_counter (
  key text not null primary key, hits int not null check (hits >= 1), expires_at timestamptz not null)`)
	require.NoError(t, err)
	db := bun.NewDB(sql.OpenDB(pgdriver.NewConnector(pgdriver.WithDSN(dsn),
		pgdriver.WithConnParams(map[string]any{"search_path": schema}))), pgdialect.New())
	t.Cleanup(func() { _ = db.Close() })
	return db
}

// rows counts the rows in limit_counter.
func rows(t *testing.T, db *bun.DB) int {
	t.Helper()
	var n int
	require.NoError(t, db.QueryRowContext(t.Context(), "select count(*) from limit_counter").Scan(&n))
	return n
}

// replica returns one server instance limiting every caller to a burst of 3 and locking a key out after 2 failed sign-ins.
func replica(store *Store) *gin.Engine {
	e := gin.New()
	e.Use(middleware.RateLimit(0.001, 3, middleware.WithRateLimitStore(store, nil)))
	e.Use(middleware.Lockout(middleware.LockoutConfig{
		Store: store, Window: time.Minute,
		Subjects: func(c *gin.Context) []middleware.Subject {
			return []middleware.Subject{{Key: "key:" + c.GetHeader("X-Key"), Max: 2}}
		},
	}))
	e.GET("/", func(c *gin.Context) {
		if c.GetHeader("X-Bad") != "" {
			c.Status(http.StatusUnauthorized)
			return
		}
		c.Status(http.StatusOK)
	})
	return e
}

// get sends one request to a replica as the given address and API key and returns the status code.
func get(e *gin.Engine, ip, key string, bad bool) int {
	req := httptest.NewRequest(http.MethodGet, "/", nil)
	req.Header.Set("X-Real-IP", ip)
	req.Header.Set("X-Key", key)
	if bad {
		req.Header.Set("X-Bad", "1")
	}
	rec := httptest.NewRecorder()
	e.ServeHTTP(rec, req)
	return rec.Code
}

// admitted sends n requests round-robin over the replicas and counts the ones that got through.
func admitted(replicas []*gin.Engine, ip string, n int) int {
	ok := 0
	for i := range n {
		if get(replicas[i%len(replicas)], ip, "", false) == http.StatusOK {
			ok++
		}
	}
	return ok
}

// TestRedisUpUsesRedis checks that while Redis answers, two replicas share its allowance and nothing is written to Postgres.
func TestRedisUpUsesRedis(t *testing.T) {
	db := testDB(t)
	mr := miniredis.RunT(t)
	client := redis.NewClient(&redis.Options{Addr: mr.Addr()})
	t.Cleanup(func() { _ = client.Close() })
	a, b := New(client, db, "svc:", nil), New(client, db, "svc:", nil)
	require.Equal(t, 3, admitted([]*gin.Engine{replica(a), replica(b)}, "1.1.1.1", 8))
	require.False(t, a.Degraded())
	require.Zero(t, rows(t, db))
	require.NotEmpty(t, mr.Keys())
}

// TestRedisDownPostgresEnforces checks that with Redis unreachable two replicas still admit exactly one shared
// allowance and lock a key out from Postgres, report degraded and log the outage once.
func TestRedisDownPostgresEnforces(t *testing.T) {
	db := testDB(t)
	mr := miniredis.RunT(t)
	client := redis.NewClient(&redis.Options{Addr: mr.Addr(), MaxRetries: -1})
	t.Cleanup(func() { _ = client.Close() })
	mr.Close()
	core, logs := observer.New(zapcore.ErrorLevel)
	log := zap.New(core)
	a, b := New(client, db, "svc:", log), New(client, db, "svc:", log)
	replicas := []*gin.Engine{replica(a), replica(b)}

	require.Equal(t, 3, admitted(replicas, "2.2.2.2", 8), "the limit holds across replicas with Redis down")
	require.Equal(t, 3, admitted(replicas, "3.3.3.3", 3), "another caller has its own allowance")
	require.True(t, a.Degraded())
	require.True(t, b.Degraded())
	require.Equal(t, 2, logs.FilterMessageSnippet("business redis unavailable").Len(), "each of the two stores logs the outage once")

	require.Equal(t, http.StatusUnauthorized, get(replicas[0], "4.4.4.4", "k1", true))
	require.Equal(t, http.StatusUnauthorized, get(replicas[1], "5.5.5.5", "k1", true))
	require.Equal(t, http.StatusTooManyRequests, get(replicas[0], "6.6.6.6", "k1", false), "the key is locked out from Postgres")
	require.Equal(t, http.StatusOK, get(replicas[1], "7.7.7.7", "k2", false))
}

// TestRedisBackClearsDegraded checks the store goes back to Redis, and stops reading degraded, once Redis answers again.
func TestRedisBackClearsDegraded(t *testing.T) {
	db := testDB(t)
	mr := miniredis.RunT(t)
	addr := mr.Addr()
	client := redis.NewClient(&redis.Options{Addr: addr, MaxRetries: -1})
	t.Cleanup(func() { _ = client.Close() })
	s := New(client, db, "svc:", nil)
	s.retry = 0
	mr.Close()
	_, err := s.Take(t.Context(), "k", 1, 1)
	require.NoError(t, err)
	require.True(t, s.Degraded())
	require.NoError(t, mr.StartAddr(addr))
	_, err = s.Take(t.Context(), "k", 1, 1)
	require.NoError(t, err)
	require.False(t, s.Degraded())
}

// TestBothDownRefuses checks that with Redis and Postgres both unreachable every request is refused with 503, never let through.
func TestBothDownRefuses(t *testing.T) {
	db := testDB(t)
	mr := miniredis.RunT(t)
	client := redis.NewClient(&redis.Options{Addr: mr.Addr(), MaxRetries: -1})
	t.Cleanup(func() { _ = client.Close() })
	mr.Close()
	require.NoError(t, db.Close())
	e := replica(New(client, db, "svc:", nil))
	for range 3 {
		require.Equal(t, http.StatusServiceUnavailable, get(e, "8.8.8.8", "k", false))
	}
}

// TestPostgresAloneAndSweep checks a store with no Redis counts in Postgres without reading degraded, and that Sweep drops ended windows.
func TestPostgresAloneAndSweep(t *testing.T) {
	db := testDB(t)
	s := New(nil, db, "svc:", nil)
	require.Equal(t, 3, admitted([]*gin.Engine{replica(s)}, "9.9.9.9", 5))
	require.False(t, s.Degraded())
	p := NewPostgres(db, "svc:")
	n, left, err := p.Fail(t.Context(), "short", 20*time.Millisecond)
	require.NoError(t, err)
	require.Equal(t, 1, n)
	require.Positive(t, left)
	time.Sleep(40 * time.Millisecond)
	n, _, err = p.Failures(t.Context(), "short")
	require.NoError(t, err)
	require.Zero(t, n, "an ended window counts nothing")
	before := rows(t, db)
	require.NoError(t, p.Sweep(t.Context()))
	require.Equal(t, before-1, rows(t, db))
}

// TestPostgresRefund checks a refund takes back one failure, drops the row with the last one and never goes below
// zero, so on Postgres alone answers other than 401 hand back the failure the lockout reserved for them.
func TestPostgresRefund(t *testing.T) {
	db := testDB(t)
	p := NewPostgres(db, "svc:")
	for range 2 {
		_, _, err := p.Fail(t.Context(), "r", time.Minute)
		require.NoError(t, err)
	}
	require.NoError(t, p.Refund(t.Context(), "r"))
	n, _, err := p.Failures(t.Context(), "r")
	require.NoError(t, err)
	require.Equal(t, 1, n)
	before := rows(t, db)
	require.NoError(t, p.Refund(t.Context(), "r"))
	require.NoError(t, p.Refund(t.Context(), "r"), "a refund with nothing left is a no-op")
	n, _, err = p.Failures(t.Context(), "r")
	require.NoError(t, err)
	require.Zero(t, n)
	require.Equal(t, before-1, rows(t, db), "the last hit's refund drops the row")

	e := replica(New(nil, db, "svc:", nil))
	for i := range 5 {
		require.Equal(t, http.StatusOK, get(e, "10.0.0."+strconv.Itoa(i), "k1", false), "a good request keeps no failure")
	}
	require.Equal(t, http.StatusUnauthorized, get(e, "10.0.1.1", "k1", true))
	require.Equal(t, http.StatusUnauthorized, get(e, "10.0.1.2", "k1", true))
	require.Equal(t, http.StatusTooManyRequests, get(e, "10.0.1.3", "k1", false))
}

// TestHungUpCallerDoesNotDegrade checks a request whose caller hung up is refused without marking Redis down, so
// clients that cancel their requests cannot push every replica onto Postgres.
func TestHungUpCallerDoesNotDegrade(t *testing.T) {
	mr := miniredis.RunT(t)
	client := redis.NewClient(&redis.Options{Addr: mr.Addr(), MaxRetries: -1})
	t.Cleanup(func() { _ = client.Close() })
	db := bun.NewDB(sql.OpenDB(pgdriver.NewConnector(pgdriver.WithDSN("postgres://nobody@127.0.0.1:1/none?sslmode=disable"))), pgdialect.New())
	t.Cleanup(func() { _ = db.Close() })
	s := New(client, db, "svc:", nil)
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	_, err := s.Take(ctx, "k", 1, 1)
	require.ErrorIs(t, err, context.Canceled)
	_, _, err = s.Fail(ctx, "k", time.Minute)
	require.ErrorIs(t, err, context.Canceled)
	require.False(t, s.Degraded(), "a hung-up caller is not a Redis outage")
	wait, err := s.Take(t.Context(), "k", 1, 1)
	require.NoError(t, err, "the next request still uses Redis")
	require.Zero(t, wait)
}
