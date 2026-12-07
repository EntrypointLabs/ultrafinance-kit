// Keeps retry keys that belong to no app in the shared idempotency_key table: console, admin and internal writes,
// counted sign-in tries and other services' callers. The steps are the shared ones in core.go. Each row names its
// caller, and with a cap a caller already holding that many live keys is refused a new one, by a plain count of its
// rows that are finished or still locked; its replays still pass. Two requests racing for a caller's last slot may
// both get one, so the cap can be passed by the number of requests running at once.

package idempotency

import (
	"context"
	"encoding/json"
	"fmt"
	"time"

	"github.com/uptrace/bun"

	"github.com/EntrypointLabs/ultrafinance-kit/middleware"
)

var ErrCallerFull = fmt.Errorf("%w: caller holds its most live idempotency keys", middleware.ErrIdempotencyStoreFull)

// KeyRow is one row of the idempotency_key table.
type KeyRow struct {
	bun.BaseModel `bun:"table:idempotency_key,alias:idempotency_key"`

	Key          string          `bun:"key,pk"`
	Caller       string          `bun:"caller"`
	RequestHash  []byte          `bun:"request_hash"`
	Status       string          `bun:"status,nullzero,default:'in_progress'"`
	LockedUntil  time.Time       `bun:"locked_until,nullzero"`
	ResponseCode *int            `bun:"response_code"`
	ResponseBody json.RawMessage `bun:"response_body,type:jsonb"`
	CreatedAt    time.Time       `bun:"created_at,nullzero,default:now()"`
	ExpiresAt    time.Time       `bun:"expires_at,nullzero"`
}

// KeyCallerFunc reads who is calling from the request context, or an empty string when nobody is named.
type KeyCallerFunc func(ctx context.Context) string

// KeyStore keeps retry keys and their answers in idempotency_key rows, optionally capping each caller's live keys.
type KeyStore struct {
	core
	caller KeyCallerFunc
	most   int
}

// NewKeys returns a store whose claims hold their key for lock, or the whole retry window when lock is 0, and that
// lets each caller named by caller hold at most perCaller live keys, or any number when perCaller is 0.
func NewKeys(db bun.IDB, lock time.Duration, key []byte, caller KeyCallerFunc, perCaller int, opts ...Option) *KeyStore {
	if caller == nil {
		caller = func(context.Context) string { return "" }
	}
	return &KeyStore{core: newCore(db, lock, key, opts), caller: caller, most: perCaller}
}

// keyTarget returns the stored key and the filter that finds its row.
func (s *KeyStore) keyTarget(key string) (string, target, error) {
	key, err := s.stored(key)
	if err != nil {
		return "", target{}, err
	}
	where := func(q bun.QueryBuilder) bun.QueryBuilder { return q.Where("key = ?", key) }
	return key, target{model: (*KeyRow)(nil), where: where}, nil
}

// Claim reserves the key for this request, or says whether it is running, finished or was used for something else.
func (s *KeyStore) Claim(ctx context.Context, key, fingerprint string, ttl time.Duration) (middleware.IdempotencyRecord, middleware.ClaimOutcome, error) {
	key, t, err := s.keyTarget(key)
	if err != nil {
		return middleware.IdempotencyRecord{}, 0, err
	}
	caller := s.caller(ctx)
	hash := s.requestHash(fingerprint)
	at := now()
	if err := s.dropExpired(ctx, t, at); err != nil {
		return middleware.IdempotencyRecord{}, 0, err
	}
	if s.most > 0 && caller != "" {
		if err := s.checkCap(ctx, t, caller, at); err != nil {
			return middleware.IdempotencyRecord{}, 0, err
		}
	}
	row := KeyRow{
		Key:         key,
		Caller:      caller,
		RequestHash: hash,
		Status:      statusInProgress,
		LockedUntil: s.lockEnd(at, ttl),
		CreatedAt:   at,
		ExpiresAt:   at.Add(ttl),
	}
	record, ok, err := s.insert(ctx, &row, fingerprint, row.LockedUntil)
	if err != nil {
		return middleware.IdempotencyRecord{}, 0, err
	}
	if ok {
		return record, middleware.ClaimAcquired, nil
	}
	return s.existing(ctx, t, fingerprint, hash, at, ttl)
}

// checkCap refuses a new key with ErrCallerFull when the caller already holds its most live keys; a key it already has passes.
func (s *KeyStore) checkCap(ctx context.Context, t target, caller string, at time.Time) error {
	exists, err := s.db.NewSelect().Model(t.model).ApplyQueryBuilder(t.where).Exists(ctx)
	if err != nil {
		return fmt.Errorf("idempotency: find key: %w", err)
	}
	if exists {
		return nil
	}
	live, err := s.db.NewSelect().Model((*KeyRow)(nil)).
		Where("caller = ?", caller).
		Where("expires_at > ?", at).
		Where("(status = ? OR locked_until > ?)", statusDone, at).
		Count(ctx)
	if err != nil {
		return fmt.Errorf("idempotency: count caller keys: %w", err)
	}
	if live >= int64(s.most) {
		return ErrCallerFull
	}
	return nil
}

// Complete stores the JSON answer for a key still held by the record's claim so later retries get the same reply.
func (s *KeyStore) Complete(ctx context.Context, key string, record middleware.IdempotencyRecord, ttl time.Duration) error {
	_, t, err := s.keyTarget(key)
	if err != nil {
		return err
	}
	return s.complete(ctx, t, record, ttl)
}

// Release frees a key still held by the same claim whose request did not produce an answer worth keeping.
func (s *KeyStore) Release(ctx context.Context, key, token string) error {
	_, t, err := s.keyTarget(key)
	if err != nil {
		return err
	}
	return s.release(ctx, t, token)
}

// These lines make the build fail if either store stops meeting the middleware's store contract.
var (
	_ middleware.IdempotencyStore = (*Store)(nil)
	_ middleware.IdempotencyStore = (*KeyStore)(nil)
)
