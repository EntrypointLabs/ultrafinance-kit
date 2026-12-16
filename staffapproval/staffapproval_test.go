// Checks the two-person rule: the requester counts once and cannot approve again, a second person approves, a repeat
// changes nothing, a reused key with another payload is refused, and only an approved request is marked executed.
// The Postgres tests read POSTGRES_TEST_DSN and build the tables in a schema of their own.

package staffapproval

import (
	"context"
	"crypto/rand"
	"database/sql"
	"os"
	"strings"
	"testing"

	"github.com/google/uuid"
	"github.com/stretchr/testify/require"
	"github.com/uptrace/bun"
	"github.com/uptrace/bun/dialect/pgdialect"
	"github.com/uptrace/bun/driver/pgdriver"

	"github.com/EntrypointLabs/ultrafinance-kit/audit"
)

// credit is a sample payload.
type credit struct {
	Amount string `json:"amount"`
}

// TestDigestFollowsPayload checks equal payloads share a digest and different ones do not.
func TestDigestFollowsPayload(t *testing.T) {
	_, one, err := Digest(credit{Amount: "1"})
	require.NoError(t, err)
	_, same, err := Digest(credit{Amount: "1"})
	require.NoError(t, err)
	_, other, err := Digest(credit{Amount: "2"})
	require.NoError(t, err)
	require.Equal(t, one, same)
	require.NotEqual(t, one, other)
}

// TestOpenRefusesBadProposal checks a proposal without a requester or with too many approvals is refused.
func TestOpenRefusesBadProposal(t *testing.T) {
	_, _, err := Open(t.Context(), nil, Proposal{Service: "s", Action: "a", TargetType: "t", TargetID: "1", IdempotencyKey: "k", Reason: "r", ApprovalsRequired: 2})
	require.ErrorIs(t, err, ErrInvalid)
	_, _, err = Open(t.Context(), nil, Proposal{Service: "s", Action: "a", TargetType: "t", TargetID: "1", IdempotencyKey: "k", Reason: "r", ApprovalsRequired: 9, RequestedBy: uuid.New()})
	require.ErrorIs(t, err, ErrInvalid)
}

// newApprovalDB connects to the test database with the approval and audit tables in a schema of their own, or skips.
func newApprovalDB(t *testing.T) *bun.DB {
	t.Helper()
	dsn := os.Getenv("POSTGRES_TEST_DSN")
	if dsn == "" {
		t.Skip("POSTGRES_TEST_DSN not set")
	}
	schema := "approval_test_" + strings.ToLower(rand.Text())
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
	tables := []any{(*audit.ChainHeadRow)(nil), (*audit.EventRow)(nil), (*audit.EventDetailRow)(nil), (*Request)(nil), (*Decision)(nil)}
	for _, table := range tables {
		_, err := db.NewCreateTable().Model(table).Exec(t.Context())
		require.NoError(t, err)
	}
	return db
}

// inTx runs fn in one transaction and returns its error.
func inTx(t *testing.T, db *bun.DB, fn func(ctx context.Context, tx bun.Tx) error) error {
	t.Helper()
	return db.RunInTx(t.Context(), nil, fn)
}

// TestTwoPersonRule walks one request from open to executed and checks every refusal on the way.
func TestTwoPersonRule(t *testing.T) {
	db := newApprovalDB(t)
	ctx := t.Context()
	alice, bob, carol := uuid.New(), uuid.New(), uuid.New()
	p := Proposal{Service: "wallet", Action: "test.credit", TargetType: "customer", TargetID: "c1", IdempotencyKey: "k1",
		Payload: credit{Amount: "5"}, Reason: "incident", ApprovalsRequired: 2, RequestedBy: alice}
	var req Request
	require.NoError(t, inTx(t, db, func(ctx context.Context, tx bun.Tx) error {
		var created bool
		var err error
		req, created, err = Open(ctx, tx, p)
		require.True(t, created)
		return err
	}))
	require.Equal(t, StatusPending, req.Status)

	require.NoError(t, inTx(t, db, func(ctx context.Context, tx bun.Tx) error {
		again, created, err := Open(ctx, tx, p)
		require.False(t, created)
		require.Equal(t, req.ID, again.ID)
		return err
	}))
	changed := p
	changed.Payload = credit{Amount: "6"}
	err := inTx(t, db, func(ctx context.Context, tx bun.Tx) error {
		_, _, err := Open(ctx, tx, changed)
		return err
	})
	require.ErrorIs(t, err, ErrKeyReused)

	err = inTx(t, db, func(ctx context.Context, tx bun.Tx) error {
		_, _, err := Approve(ctx, tx, req.ID, alice, "")
		return err
	})
	require.ErrorIs(t, err, ErrOwnRequest, "the requester cannot approve twice")
	err = inTx(t, db, func(ctx context.Context, tx bun.Tx) error {
		_, err := MarkExecuted(ctx, tx, req.ID, nil)
		return err
	})
	require.ErrorIs(t, err, ErrNotApproved)

	for i, wantReady := range []bool{true, false} {
		require.NoError(t, inTx(t, db, func(ctx context.Context, tx bun.Tx) error {
			got, ready, err := Approve(ctx, tx, req.ID, bob, "checked")
			require.Equal(t, wantReady, ready, "approval %d", i)
			require.Equal(t, StatusApproved, got.Status)
			return err
		}))
	}
	decisions, err := Decisions(ctx, db, req.ID)
	require.NoError(t, err)
	require.Len(t, decisions, 2, "bob's repeat did not count again")

	require.NoError(t, inTx(t, db, func(ctx context.Context, tx bun.Tx) error {
		_, err := MarkExecuted(ctx, tx, req.ID, map[string]string{"tx": "1"})
		return err
	}))
	err = inTx(t, db, func(ctx context.Context, tx bun.Tx) error {
		_, err := MarkExecuted(ctx, tx, req.ID, nil)
		return err
	})
	require.ErrorIs(t, err, ErrNotApproved, "an executed request runs once")
	err = inTx(t, db, func(ctx context.Context, tx bun.Tx) error {
		_, _, err := Approve(ctx, tx, req.ID, carol, "")
		return err
	})
	require.ErrorIs(t, err, ErrNotPending)

	rows, err := List(ctx, db, Filter{Service: "wallet", Status: StatusExecuted}, uuid.Nil, 10)
	require.NoError(t, err)
	require.Len(t, rows, 1)
	events, err := db.NewSelect().Model((*audit.EventRow)(nil)).Count(ctx)
	require.NoError(t, err)
	require.EqualValues(t, 3, events, "requested, approved and executed")
}

// TestRejectAndSingleApproval checks a rejected request cannot be approved and a one-approval request is approved on opening.
func TestRejectAndSingleApproval(t *testing.T) {
	db := newApprovalDB(t)
	alice, bob := uuid.New(), uuid.New()
	base := Proposal{Service: "wallet", Action: "test.cancel", TargetType: "app", TargetID: "1", Payload: credit{}, Reason: "r", RequestedBy: alice}
	two, one := base, base
	two.IdempotencyKey, two.ApprovalsRequired = "two", 2
	one.IdempotencyKey, one.ApprovalsRequired = "one", 1
	var pending, single Request
	require.NoError(t, inTx(t, db, func(ctx context.Context, tx bun.Tx) error {
		var err error
		if pending, _, err = Open(ctx, tx, two); err != nil {
			return err
		}
		single, _, err = Open(ctx, tx, one)
		return err
	}))
	require.Equal(t, StatusApproved, single.Status)
	require.NoError(t, inTx(t, db, func(ctx context.Context, tx bun.Tx) error {
		got, err := Reject(ctx, tx, pending.ID, alice, "withdrawn")
		require.Equal(t, StatusRejected, got.Status)
		return err
	}))
	err := inTx(t, db, func(ctx context.Context, tx bun.Tx) error {
		_, _, err := Approve(ctx, tx, pending.ID, bob, "")
		return err
	})
	require.ErrorIs(t, err, ErrNotPending)
}
