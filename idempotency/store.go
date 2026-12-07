// Keeps API retry keys in the shared idempotency_record table, scoped to one app. The steps are the shared ones in
// core.go; this file only names the app's row: the caller hook reads the app from the request, and a namespace keeps
// each service's keys apart in the shared table.

package idempotency

import (
	"context"
	"encoding/json"
	"errors"
	"time"

	"github.com/google/uuid"
	"github.com/uptrace/bun"

	"github.com/EntrypointLabs/ultrafinance-kit/middleware"
)

var ErrNoCaller = errors.New("idempotency: no app caller on request")

// Row is one row of the idempotency_record table.
type Row struct {
	bun.BaseModel `bun:"table:idempotency_record,alias:idempotency_record"`

	AppID        int             `bun:"app_id,pk"`
	Key          string          `bun:"key,pk"`
	APIKeyID     *uuid.UUID      `bun:"api_key_id"`
	Method       string          `bun:"method"`
	Path         string          `bun:"path"`
	RequestHash  []byte          `bun:"request_hash"`
	Status       string          `bun:"status,nullzero,default:'in_progress'"`
	LockedUntil  time.Time       `bun:"locked_until,nullzero"`
	ResponseCode *int            `bun:"response_code"`
	ResponseBody json.RawMessage `bun:"response_body,type:jsonb"`
	CreatedAt    time.Time       `bun:"created_at,nullzero,default:now()"`
	ExpiresAt    time.Time       `bun:"expires_at,nullzero"`
}

// Caller says which app and API key a request belongs to, and its method and path.
type Caller struct {
	AppID    int
	APIKeyID *uuid.UUID
	Method   string
	Path     string
}

// CallerFunc reads the caller from the request context; ok is false when the request has no app caller.
type CallerFunc func(ctx context.Context) (Caller, bool)

// Store keeps API retry keys and their answers in the app's idempotency_record rows.
type Store struct {
	core
	caller CallerFunc
}

// New returns a store that holds a running request's key for the given lock time and finds the app with caller.
func New(db bun.IDB, lock time.Duration, key []byte, caller CallerFunc, opts ...Option) *Store {
	return &Store{core: newCore(db, lock, key, opts), caller: caller}
}

// appTarget returns the request's caller, its stored key and the filter that finds its row.
func (s *Store) appTarget(ctx context.Context, key string) (Caller, string, target, error) {
	caller, ok := s.caller(ctx)
	if !ok {
		return Caller{}, "", target{}, ErrNoCaller
	}
	key, err := s.stored(key)
	if err != nil {
		return Caller{}, "", target{}, err
	}
	where := func(q bun.QueryBuilder) bun.QueryBuilder {
		return q.Where("app_id = ?", caller.AppID).Where("key = ?", key)
	}
	return caller, key, target{model: (*Row)(nil), where: where}, nil
}

// Claim reserves the key for this request, or says whether it is running, finished or was used for something else.
func (s *Store) Claim(ctx context.Context, key, fingerprint string, ttl time.Duration) (middleware.IdempotencyRecord, middleware.ClaimOutcome, error) {
	caller, key, t, err := s.appTarget(ctx, key)
	if err != nil {
		return middleware.IdempotencyRecord{}, 0, err
	}
	hash := s.requestHash(fingerprint)
	at := now()
	if err := s.dropExpired(ctx, t, at); err != nil {
		return middleware.IdempotencyRecord{}, 0, err
	}
	row := Row{
		AppID:       caller.AppID,
		Key:         key,
		APIKeyID:    caller.APIKeyID,
		Method:      caller.Method,
		Path:        caller.Path,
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

// Complete stores the JSON answer for a key still held by the record's claim so later retries get the same reply.
func (s *Store) Complete(ctx context.Context, key string, record middleware.IdempotencyRecord, ttl time.Duration) error {
	_, _, t, err := s.appTarget(ctx, key)
	if err != nil {
		return err
	}
	return s.complete(ctx, t, record, ttl)
}

// Release frees a key still held by the same claim whose request did not produce an answer worth keeping.
func (s *Store) Release(ctx context.Context, key, token string) error {
	_, _, t, err := s.appTarget(ctx, key)
	if err != nil {
		return err
	}
	return s.release(ctx, t, token)
}
