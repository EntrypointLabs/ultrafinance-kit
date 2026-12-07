package middleware

import (
	"context"
	"errors"
	"time"
)

var ErrIdempotencyStoreFull = errors.New("middleware: idempotency store full")

var ErrIdempotencyClaimLost = errors.New("middleware: idempotency claim taken over by a later request")

// ClaimOutcome says what happened when a request tried to reserve its key.
type ClaimOutcome int

// These are the possible results of trying to reserve a key.
const (
	// ClaimAcquired means the key was free and is now reserved for this request.
	ClaimAcquired ClaimOutcome = iota
	// ClaimInFlight means an earlier request with the same key is still running.
	ClaimInFlight
	// ClaimMismatch means the key was already used for a different request.
	ClaimMismatch
	// ClaimReplay means the same request already finished and its answer can be sent again.
	ClaimReplay
)

// IdempotencyRecord is what is stored for a key: the request fingerprint, the claim's token and, once done, the answer.
type IdempotencyRecord struct {
	Fingerprint string `json:"fingerprint"`
	Token       string `json:"token,omitempty"`
	Completed   bool   `json:"completed"`
	Status      int    `json:"status,omitempty"`
	ContentType string `json:"contentType,omitempty"`
	Body        []byte `json:"body,omitempty"`
}

// IdempotencyStore is a place to reserve request keys and keep their answers.
type IdempotencyStore interface {
	Claim(ctx context.Context, key, fingerprint string, ttl time.Duration) (IdempotencyRecord, ClaimOutcome, error)
	Complete(ctx context.Context, key string, record IdempotencyRecord, ttl time.Duration) error
	Release(ctx context.Context, key, token string) error
}

// outcomeFor compares a stored record with a new request and says whether it is different, running or finished.
func outcomeFor(existing IdempotencyRecord, fingerprint string) ClaimOutcome {
	switch {
	case existing.Fingerprint != fingerprint:
		return ClaimMismatch
	case !existing.Completed:
		return ClaimInFlight
	default:
		return ClaimReplay
	}
}
