// Checks without a database that a missing caller is refused, the stored fingerprint is keyed and stable, and a
// namespace prefixes keys. With POSTGRES_TEST_DSN set it proves on throwaway tables that a taken-over claim cannot touch
// the newer one, racing replicas get one result, a caller's key cap holds and a claim without a lock lasts the window.

package idempotency

import (
	"context"
	"crypto/rand"
	"database/sql"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/gin-gonic/gin"
	"github.com/stretchr/testify/require"
	"github.com/uptrace/bun"
	"github.com/uptrace/bun/dialect/pgdialect"
	"github.com/uptrace/bun/driver/pgdriver"

	"github.com/EntrypointLabs/ultrafinance-kit/httperror"
	"github.com/EntrypointLabs/ultrafinance-kit/middleware"
)

// TestClaimWithoutCallerIsRefused checks that a request with no app caller never reaches the database.
func TestClaimWithoutCallerIsRefused(t *testing.T) {
	s := New(nil, time.Minute, []byte("k"), func(context.Context) (Caller, bool) { return Caller{}, false })
	_, _, err := s.Claim(context.Background(), "key", "abcd", time.Hour)
	require.ErrorIs(t, err, ErrNoCaller)
	require.ErrorIs(t, s.Release(context.Background(), "key", "1"), ErrNoCaller)
}

// TestRequestHashIsKeyed checks that the stored fingerprint depends on both the request and the store's key.
func TestRequestHashIsKeyed(t *testing.T) {
	a := New(nil, time.Minute, []byte("one"), nil)
	b := New(nil, time.Minute, []byte("two"), nil)
	require.Equal(t, a.requestHash("x"), a.requestHash("x"))
	require.NotEqual(t, a.requestHash("x"), a.requestHash("y"))
	require.NotEqual(t, a.requestHash("x"), b.requestHash("x"))
}

// TestNamespacePrefixesKeys checks that a namespaced store keeps keys apart and refuses one that no longer fits.
func TestNamespacePrefixesKeys(t *testing.T) {
	plain := New(nil, time.Minute, nil, nil)
	wallet := New(nil, time.Minute, nil, nil, WithNamespace("wallet"))
	a, err := plain.stored("k")
	require.NoError(t, err)
	b, err := wallet.stored("k")
	require.NoError(t, err)
	require.Equal(t, "k", a)
	require.Equal(t, "wallet:k", b)
	_, err = wallet.stored(strings.Repeat("x", 250))
	require.Error(t, err)
}

// testTable creates a throwaway schema holding the idempotency_record and idempotency_key tables and returns a handle that uses it.
func testTable(t *testing.T) *bun.DB {
	t.Helper()
	dsn := os.Getenv("POSTGRES_TEST_DSN")
	if dsn == "" {
		t.Skip("POSTGRES_TEST_DSN not set")
	}
	schema := "idem_" + strings.ToLower(rand.Text())
	admin := bun.NewDB(sql.OpenDB(pgdriver.NewConnector(pgdriver.WithDSN(dsn))), pgdialect.New())
	t.Cleanup(func() {
		_, _ = admin.ExecContext(context.Background(), "drop schema if exists "+schema+" cascade")
		_ = admin.Close()
	})
	_, err := admin.ExecContext(t.Context(), "create schema "+schema+`;
create table `+schema+`.idempotency_record (
  app_id int not null, key text not null, api_key_id uuid, method text not null, path text not null,
  request_hash bytea not null, status text not null default 'in_progress', locked_until timestamptz not null,
  response_code int, response_body json, created_at timestamptz not null default now(),
  expires_at timestamptz not null, primary key (app_id, key));
create table `+schema+`.idempotency_key (
  key text not null primary key, caller text not null default '', request_hash bytea not null,
  status text not null default 'in_progress', locked_until timestamptz not null, response_code int,
  response_body json, created_at timestamptz not null default now(), expires_at timestamptz not null)`)
	require.NoError(t, err)
	db := bun.NewDB(sql.OpenDB(pgdriver.NewConnector(pgdriver.WithDSN(dsn),
		pgdriver.WithConnParams(map[string]any{"search_path": schema}))), pgdialect.New())
	t.Cleanup(func() { _ = db.Close() })
	return db
}

// TestTakenOverClaimIsFenced lets one claim run out, has a second request take it over and proves the first can no longer touch it.
func TestTakenOverClaimIsFenced(t *testing.T) {
	db := testTable(t)
	caller := func(context.Context) (Caller, bool) { return Caller{AppID: 1, Method: "POST", Path: "/x"}, true }
	s := New(db, 5*time.Millisecond, []byte("k"), caller)
	ctx := t.Context()
	old, outcome, err := s.Claim(ctx, "key", "f", time.Hour)
	require.NoError(t, err)
	require.Equal(t, middleware.ClaimAcquired, outcome)
	time.Sleep(20 * time.Millisecond)
	s.lock = time.Minute
	newer, outcome, err := s.Claim(ctx, "key", "f", time.Hour)
	require.NoError(t, err)
	require.Equal(t, middleware.ClaimAcquired, outcome)
	require.NotEqual(t, old.Token, newer.Token)

	stale := middleware.IdempotencyRecord{Fingerprint: "f", Token: old.Token, Completed: true, Status: http.StatusOK, Body: []byte(`{"from":"old"}`)}
	require.ErrorIs(t, s.Complete(ctx, "key", stale, time.Hour), middleware.ErrIdempotencyClaimLost)
	require.NoError(t, s.Release(ctx, "key", old.Token))
	_, outcome, err = s.Claim(ctx, "key", "f", time.Hour)
	require.NoError(t, err)
	require.Equal(t, middleware.ClaimInFlight, outcome)

	done := middleware.IdempotencyRecord{Fingerprint: "f", Token: newer.Token, Completed: true, Status: http.StatusCreated, Body: []byte(`{"from":"newer"}`)}
	require.NoError(t, s.Complete(ctx, "key", done, time.Hour))
	replay, outcome, err := s.Claim(ctx, "key", "f", time.Hour)
	require.NoError(t, err)
	require.Equal(t, middleware.ClaimReplay, outcome)
	require.Equal(t, http.StatusCreated, replay.Status)
	require.JSONEq(t, `{"from":"newer"}`, string(replay.Body))
}

// TestAnswerBodies checks that an empty answer replays empty, a non-JSON answer is refused rather than stored as null and a JSON answer replays byte for byte.
func TestAnswerBodies(t *testing.T) {
	db := testTable(t)
	caller := func(context.Context) (Caller, bool) { return Caller{AppID: 1, Method: "POST", Path: "/x"}, true }
	s := New(db, time.Minute, []byte("k"), caller)
	ctx := t.Context()
	claim, _, err := s.Claim(ctx, "text", "f", time.Hour)
	require.NoError(t, err)
	text := middleware.IdempotencyRecord{Fingerprint: "f", Token: claim.Token, Completed: true, Status: http.StatusOK, Body: []byte("plain text")}
	require.ErrorIs(t, s.Complete(ctx, "text", text, time.Hour), ErrNotJSON)

	claim, _, err = s.Claim(ctx, "empty", "f", time.Hour)
	require.NoError(t, err)
	empty := middleware.IdempotencyRecord{Fingerprint: "f", Token: claim.Token, Completed: true, Status: http.StatusNoContent}
	require.NoError(t, s.Complete(ctx, "empty", empty, time.Hour))
	replay, outcome, err := s.Claim(ctx, "empty", "f", time.Hour)
	require.NoError(t, err)
	require.Equal(t, middleware.ClaimReplay, outcome)
	require.Equal(t, http.StatusNoContent, replay.Status)
	require.Empty(t, replay.Body)

	claim, _, err = s.Claim(ctx, "ordered", "f", time.Hour)
	require.NoError(t, err)
	first := []byte(`{"zebra":1, "apple":{"b":2,"a":1},"mango":[3,1]}`)
	ordered := middleware.IdempotencyRecord{Fingerprint: "f", Token: claim.Token, Completed: true, Status: http.StatusCreated, Body: first}
	require.NoError(t, s.Complete(ctx, "ordered", ordered, time.Hour))
	replay, outcome, err = s.Claim(ctx, "ordered", "f", time.Hour)
	require.NoError(t, err)
	require.Equal(t, middleware.ClaimReplay, outcome)
	require.Equal(t, first, replay.Body)
}

// TestKeyStoreReplicasAgree races two replicas for one key and checks exactly one runs it and the other replays its answer.
func TestKeyStoreReplicasAgree(t *testing.T) {
	db := testTable(t)
	ctx := t.Context()
	replicas := []*KeyStore{NewKeys(db, time.Minute, []byte("k"), nil, 0), NewKeys(db, time.Minute, []byte("k"), nil, 0)}
	type result struct {
		record  middleware.IdempotencyRecord
		outcome middleware.ClaimOutcome
		err     error
	}
	results := make(chan result, 2)
	for _, s := range replicas {
		go func() {
			record, outcome, err := s.Claim(ctx, "order-1", "f", time.Hour)
			results <- result{record, outcome, err}
		}()
	}
	won := 0
	var claim middleware.IdempotencyRecord
	for range 2 {
		r := <-results
		require.NoError(t, r.err)
		if r.outcome == middleware.ClaimAcquired {
			won++
			claim = r.record
		} else {
			require.Equal(t, middleware.ClaimInFlight, r.outcome)
		}
	}
	require.Equal(t, 1, won, "exactly one replica runs the request")
	claim.Completed, claim.Status, claim.Body = true, http.StatusCreated, []byte(`{"id":1}`)
	require.NoError(t, replicas[0].Complete(ctx, "order-1", claim, time.Hour))
	for _, s := range replicas {
		replay, outcome, err := s.Claim(ctx, "order-1", "f", time.Hour)
		require.NoError(t, err)
		require.Equal(t, middleware.ClaimReplay, outcome)
		require.JSONEq(t, `{"id":1}`, string(replay.Body))
	}
	_, outcome, err := replicas[1].Claim(ctx, "order-1", "other", time.Hour)
	require.NoError(t, err)
	require.Equal(t, middleware.ClaimMismatch, outcome)
}

// TestKeyStoreCallerCap checks a caller at its cap is refused a new key while its replays, other callers and freed keys still pass.
func TestKeyStoreCallerCap(t *testing.T) {
	db := testTable(t)
	ctx := t.Context()
	callerOf := func(ctx context.Context) string { name, _ := ctx.Value(callerName{}).(string); return name }
	s := NewKeys(db, time.Minute, []byte("k"), callerOf, 2, WithNamespace("routing"))
	as := func(name string) context.Context { return context.WithValue(ctx, callerName{}, name) }
	done := func(name, key string) {
		claim, outcome, err := s.Claim(as(name), key, "f", time.Hour)
		require.NoError(t, err)
		require.Equal(t, middleware.ClaimAcquired, outcome)
		claim.Completed, claim.Status = true, http.StatusCreated
		require.NoError(t, s.Complete(as(name), key, claim, time.Hour))
	}
	done("a", "k1")
	running, _, err := s.Claim(as("a"), "k2", "f", time.Hour)
	require.NoError(t, err)
	_, _, err = s.Claim(as("a"), "k3", "f", time.Hour)
	require.ErrorIs(t, err, ErrCallerFull)
	require.ErrorIs(t, err, middleware.ErrIdempotencyStoreFull)
	_, outcome, err := s.Claim(as("a"), "k1", "f", time.Hour)
	require.NoError(t, err)
	require.Equal(t, middleware.ClaimReplay, outcome, "a caller at the cap still replays its own keys")
	done("b", "k3")
	require.NoError(t, s.Release(as("a"), "k2", running.Token))
	done("a", "k4")
}

// callerName is the context key the cap test names its caller under.
type callerName struct{}

// TestKeyStoreNoLockHoldsWindow checks a store with no claim lock keeps a running key for the whole window, as counted sign-in tries need.
func TestKeyStoreNoLockHoldsWindow(t *testing.T) {
	db := testTable(t)
	ctx := t.Context()
	s := NewKeys(db, 0, []byte("k"), nil, 0)
	claim, outcome, err := s.Claim(ctx, "try:0", "signin", 50*time.Millisecond)
	require.NoError(t, err)
	require.Equal(t, middleware.ClaimAcquired, outcome)
	_, outcome, err = s.Claim(ctx, "try:0", "signin", 50*time.Millisecond)
	require.NoError(t, err)
	require.Equal(t, middleware.ClaimInFlight, outcome)
	require.NoError(t, s.Release(ctx, "try:0", claim.Token))
	_, outcome, err = s.Claim(ctx, "try:0", "signin", 50*time.Millisecond)
	require.NoError(t, err)
	require.Equal(t, middleware.ClaimAcquired, outcome)
	time.Sleep(80 * time.Millisecond)
	_, outcome, err = s.Claim(ctx, "try:0", "signin", 50*time.Millisecond)
	require.NoError(t, err)
	require.Equal(t, middleware.ClaimAcquired, outcome, "the window ended, so the slot is free again")
}

// TestTransientRefusalIsNotKept checks on Postgres that a paused refusal frees its key so the same key places the trade once the pause ends, while a refusal after acting is replayed without acting again.
func TestTransientRefusalIsNotKept(t *testing.T) {
	db := testTable(t)
	gin.SetMode(gin.TestMode)
	paused := true
	acted := 0
	e := gin.New()
	e.Use(middleware.Idempotency(time.Hour, middleware.WithIdempotencyStore(NewKeys(db, time.Minute, []byte("k"), nil, 0))))
	e.POST("/trades", func(c *gin.Context) {
		if paused {
			httperror.Write(c, httperror.New(http.StatusLocked, "signing_paused", "trading is paused for this business").AsTransient())
			return
		}
		acted++
		c.JSON(http.StatusCreated, gin.H{"trade": acted})
	})
	e.POST("/sends", func(c *gin.Context) {
		acted++
		httperror.Write(c, httperror.New(http.StatusUnprocessableEntity, "rejected", "the venue refused the order"))
	})
	send := func(path string) *httptest.ResponseRecorder {
		req := httptest.NewRequest(http.MethodPost, path, strings.NewReader(`{}`))
		req.Header.Set(middleware.IdempotencyKeyHeader, "k1")
		rec := httptest.NewRecorder()
		e.ServeHTTP(rec, req)
		return rec
	}
	require.Equal(t, http.StatusLocked, send("/trades").Code)
	require.Equal(t, http.StatusLocked, send("/trades").Code)
	paused = false
	placed := send("/trades")
	require.Equal(t, http.StatusCreated, placed.Code)
	replayed := send("/trades")
	require.Equal(t, "true", replayed.Header().Get(middleware.IdempotencyReplayedHeader))
	require.Equal(t, placed.Body.String(), replayed.Body.String())
	require.Equal(t, 1, acted)
	first := send("/sends")
	second := send("/sends")
	require.Equal(t, http.StatusUnprocessableEntity, second.Code)
	require.Equal(t, first.Body.String(), second.Body.String())
	require.Equal(t, 2, acted)
}
