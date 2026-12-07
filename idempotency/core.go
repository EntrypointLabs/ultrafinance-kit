// The claim, replay, take-over, complete and release steps both stores share. Each step works on one target: the
// table model and the filter that finds this request's row, so the app store and the key store differ only in
// their rows. Claim deletes the key's expired row, then inserts a new one marked in progress; if a row already
// exists it compares keyed request fingerprints and answers replay, mismatch or still running, taking over a running
// request whose lock has run out. Each claim's lock end time is its token: Complete saves a JSON answer and Release
// deletes an unfinished row only while that token still matches, so a request that was taken over cannot touch the
// newer claim.

package idempotency

import (
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"strconv"
	"time"

	"github.com/uptrace/bun"

	"github.com/EntrypointLabs/ultrafinance-kit/middleware"
)

// These are the two states of a stored request, the content type every stored answer has and the longest key.
const (
	statusInProgress = "in_progress"
	statusDone       = "done"
	contentTypeJSON  = "application/json; charset=utf-8"
	maxStoredKey     = 255
)

var ErrNotJSON = errors.New("idempotency: answer is not JSON and cannot be stored")

// core holds what both stores share: the database, the claim lock, the fingerprint key and the namespace.
type core struct {
	db        bun.IDB
	lock      time.Duration
	key       []byte
	namespace string
}

// Option changes one optional setting of a store.
type Option func(*core)

// WithNamespace stores every key under the given service name, so services sharing the table never see each other's keys.
func WithNamespace(name string) Option {
	return func(c *core) {
		c.namespace = name + ":"
	}
}

// target is the table one request's key lives in and the filter that finds its row.
type target struct {
	model any
	where func(bun.QueryBuilder) bun.QueryBuilder
}

// newCore returns the shared settings with every option applied.
func newCore(db bun.IDB, lock time.Duration, key []byte, opts []Option) core {
	c := core{db: db, lock: lock, key: key}
	for _, opt := range opts {
		opt(&c)
	}
	return c
}

// stored returns the key as it is kept in the table, under the store's namespace.
func (c *core) stored(key string) (string, error) {
	full := c.namespace + key
	if len(full) > maxStoredKey {
		return "", fmt.Errorf("idempotency: key longer than %d characters with its namespace", maxStoredKey)
	}
	return full, nil
}

// requestHash returns the keyed fingerprint stored for a request, so stored bytes cannot be used to guess bodies.
func (c *core) requestHash(fingerprint string) []byte {
	h := hmac.New(sha256.New, c.key)
	h.Write([]byte(fingerprint))
	return h.Sum(nil)
}

// now returns the current time rounded the way Postgres stores it.
func now() time.Time {
	return time.Now().UTC().Truncate(time.Microsecond)
}

// lockEnd returns when a claim made at the given time stops holding its key: after the lock, or the whole ttl without one.
func (c *core) lockEnd(at time.Time, ttl time.Duration) time.Time {
	hold := ttl
	if c.lock > 0 {
		hold = c.lock
	}
	return at.Add(hold).Truncate(time.Microsecond)
}

// tokenFor turns a claim's lock end time into the token handed back to the caller.
func tokenFor(lockedUntil time.Time) string {
	return strconv.FormatInt(lockedUntil.UnixMicro(), 10)
}

// lockedUntil turns a claim token back into the lock end time stored on the row.
func lockedUntil(token string) (time.Time, error) {
	micros, err := strconv.ParseInt(token, 10, 64)
	if err != nil {
		return time.Time{}, fmt.Errorf("idempotency: bad claim token: %w", err)
	}
	return time.UnixMicro(micros).UTC(), nil
}

// dropExpired deletes the target's row once its retry window has ended.
func (c *core) dropExpired(ctx context.Context, t target, at time.Time) error {
	if _, err := c.db.NewDelete().Model(t.model).ApplyQueryBuilder(t.where).Where("expires_at <= ?", at).Exec(ctx); err != nil {
		return fmt.Errorf("idempotency: drop expired: %w", err)
	}
	return nil
}

// insert adds row unless the key already has one, and answers acquired with the claim's token when it did.
func (c *core) insert(ctx context.Context, row any, fingerprint string, until time.Time) (middleware.IdempotencyRecord, bool, error) {
	res, err := c.db.NewInsert().Model(row).On("conflict do nothing").Exec(ctx)
	if err != nil {
		return middleware.IdempotencyRecord{}, false, fmt.Errorf("idempotency: claim: %w", err)
	}
	if n, _ := res.RowsAffected(); n == 1 {
		return middleware.IdempotencyRecord{Fingerprint: fingerprint, Token: tokenFor(until)}, true, nil
	}
	return middleware.IdempotencyRecord{}, false, nil
}

// existing compares the stored request with the new one and takes over a running request whose lock ran out.
func (c *core) existing(ctx context.Context, t target, fingerprint string, hash []byte, at time.Time, ttl time.Duration) (middleware.IdempotencyRecord, middleware.ClaimOutcome, error) {
	var (
		storedHash []byte
		status     string
		code       *int
		body       json.RawMessage
	)
	err := c.db.NewSelect().Model(t.model).Column("request_hash", "status", "response_code", "response_body").
		ApplyQueryBuilder(t.where).Scan(ctx, &storedHash, &status, &code, &body)
	if errors.Is(err, sql.ErrNoRows) {
		return middleware.IdempotencyRecord{}, middleware.ClaimInFlight, nil
	}
	if err != nil {
		return middleware.IdempotencyRecord{}, 0, fmt.Errorf("idempotency: read: %w", err)
	}
	if !hmac.Equal(storedHash, hash) {
		return middleware.IdempotencyRecord{}, middleware.ClaimMismatch, nil
	}
	record := middleware.IdempotencyRecord{Fingerprint: fingerprint}
	if status == statusDone {
		record.Completed = true
		record.Status = *code
		if len(body) > 0 && string(body) != "null" {
			record.ContentType = contentTypeJSON
			record.Body = body
		}
		return record, middleware.ClaimReplay, nil
	}
	until := c.lockEnd(at, ttl)
	res, err := c.db.NewUpdate().Model(t.model).
		Set("locked_until = ?", until).
		ApplyQueryBuilder(t.where).
		Where("status = ?", statusInProgress).
		Where("locked_until <= ?", at).
		Exec(ctx)
	if err != nil {
		return middleware.IdempotencyRecord{}, 0, fmt.Errorf("idempotency: take over: %w", err)
	}
	if n, _ := res.RowsAffected(); n == 1 {
		record.Token = tokenFor(until)
		return record, middleware.ClaimAcquired, nil
	}
	return record, middleware.ClaimInFlight, nil
}

// complete stores the JSON answer for a key still held by the record's claim so later retries get the same reply.
func (c *core) complete(ctx context.Context, t target, record middleware.IdempotencyRecord, ttl time.Duration) error {
	until, err := lockedUntil(record.Token)
	if err != nil {
		return err
	}
	body := json.RawMessage(record.Body)
	switch {
	case len(body) == 0:
		body = json.RawMessage("null")
	case !json.Valid(body):
		return ErrNotJSON
	}
	res, err := c.db.NewUpdate().Model(t.model).
		Set("status = ?", statusDone).
		Set("response_code = ?", record.Status).
		Set("response_body = ?", body).
		Set("expires_at = ?", now().Add(ttl)).
		ApplyQueryBuilder(t.where).
		Where("status = ?", statusInProgress).
		Where("locked_until = ?", until).
		Exec(ctx)
	if err != nil {
		return fmt.Errorf("idempotency: complete: %w", err)
	}
	if n, _ := res.RowsAffected(); n == 0 {
		return middleware.ErrIdempotencyClaimLost
	}
	return nil
}

// release deletes an unfinished row still held by the same claim.
func (c *core) release(ctx context.Context, t target, token string) error {
	until, err := lockedUntil(token)
	if err != nil {
		return err
	}
	_, err = c.db.NewDelete().Model(t.model).
		ApplyQueryBuilder(t.where).
		Where("status = ?", statusInProgress).
		Where("locked_until = ?", until).
		Exec(ctx)
	if err != nil {
		return fmt.Errorf("idempotency: release: %w", err)
	}
	return nil
}
