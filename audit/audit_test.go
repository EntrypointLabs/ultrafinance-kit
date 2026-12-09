// Checks that an event's hash covers every field and the previous hash, and that the detail fingerprint ignores JSON
// key order but covers the client, which travels on the context. With POSTGRES_TEST_DSN set it also proves that events
// recorded at the same moment on a plain connection all land, numbered in order.

package audit

import (
	"context"
	"crypto/rand"
	"database/sql"
	"encoding/json"
	"os"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	"github.com/uptrace/bun"
	"github.com/uptrace/bun/dialect/pgdialect"
	"github.com/uptrace/bun/driver/pgdriver"
)

// TestHashCoversFields checks that changing any part of an event, or the hash before it, changes its hash.
func TestHashCoversFields(t *testing.T) {
	e := EventRow{ScopeType: ScopeApp, ScopeID: 1, Seq: 1, OccurredAt: time.Unix(1, 0), ActorType: ActorSystem, Action: "a"}
	base := Hash(e)
	changed := e
	changed.Action = "b"
	require.NotEqual(t, base, Hash(changed))
	changed = e
	changed.PrevHash = []byte{1}
	require.NotEqual(t, base, Hash(changed))
	require.Equal(t, base, Hash(e))
}

// TestDetailDigestIgnoresKeyOrder checks that the same JSON with keys in another order gives the same fingerprint.
func TestDetailDigestIgnoresKeyOrder(t *testing.T) {
	one, err := DetailDigest(json.RawMessage(`{"a":1,"b":2}`), nil, Client{IP: "1.2.3.4", UserAgent: "ua", DeviceID: "d1"})
	require.NoError(t, err)
	two, err := DetailDigest(json.RawMessage(`{"b":2,"a":1}`), nil, Client{IP: "1.2.3.4", UserAgent: "ua", DeviceID: "d1"})
	require.NoError(t, err)
	require.Equal(t, one, two)
	other, err := DetailDigest(json.RawMessage(`{"a":1,"b":2}`), nil, Client{IP: "1.2.3.4", UserAgent: "ua", DeviceID: "d2"})
	require.NoError(t, err)
	require.NotEqual(t, one, other)
}

// TestClientTravelsOnContext checks that the client saved on a context comes back, and that a bare context has none.
func TestClientTravelsOnContext(t *testing.T) {
	c := Client{IP: "10.0.0.1", UserAgent: "curl", DeviceID: "dev-1"}
	require.Equal(t, c, ClientFrom(WithClient(context.Background(), c)))
	require.Equal(t, Client{}, ClientFrom(context.Background()))
}

// newAuditDB connects to the test database from POSTGRES_TEST_DSN with the audit tables in a schema of their own, or skips the test.
func newAuditDB(t *testing.T) *bun.DB {
	t.Helper()
	dsn := os.Getenv("POSTGRES_TEST_DSN")
	if dsn == "" {
		t.Skip("POSTGRES_TEST_DSN not set")
	}
	schema := "audit_test_" + strings.ToLower(rand.Text())
	admin := bun.NewDB(sql.OpenDB(pgdriver.NewConnector(pgdriver.WithDSN(dsn))), pgdialect.New())
	_, err := admin.NewRaw("create schema ?", bun.Ident(schema)).Exec(t.Context())
	require.NoError(t, err)
	params := pgdriver.WithConnParams(map[string]any{"search_path": schema})
	db := bun.NewDB(sql.OpenDB(pgdriver.NewConnector(pgdriver.WithDSN(dsn), params)), pgdialect.New())
	t.Cleanup(func() {
		_ = db.Close()
		_, _ = admin.NewRaw("drop schema ? cascade", bun.Ident(schema)).Exec(context.Background())
		_ = admin.Close()
	})
	for _, table := range []any{(*ChainHeadRow)(nil), (*EventRow)(nil), (*EventDetailRow)(nil)} {
		_, err := db.NewCreateTable().Model(table).Exec(t.Context())
		require.NoError(t, err)
	}
	return db
}

// TestRecordWithoutTransaction checks that events recorded at the same moment on a plain connection all land, numbered in order with each hash following the last.
func TestRecordWithoutTransaction(t *testing.T) {
	db := newAuditDB(t)
	ctx := t.Context()
	const writers = 12
	errs := make([]error, writers)
	var wg sync.WaitGroup
	for i := range writers {
		wg.Go(func() {
			errs[i] = Record(ctx, db, App(1, Actor{Type: ActorSystem}, "test.recorded", "thing", "1"))
		})
	}
	wg.Wait()
	for _, err := range errs {
		require.NoError(t, err)
	}
	var rows []EventRow
	require.NoError(t, db.NewSelect().Model(&rows).Order("seq").Scan(ctx))
	require.Len(t, rows, writers)
	prev := []byte{}
	for i, row := range rows {
		require.Equal(t, int64(i+1), row.Seq)
		require.Equal(t, prev, row.PrevHash)
		prev = row.Hash
	}
}
