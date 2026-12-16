// Marks revoked API keys on the business Redis so a service that caches key checks stops trusting a key the moment it
// is revoked. The marks share one name outside every service's own namespace and live longer than any cached pass, so a
// pass cached before the revocation always expires while its key is still marked.

package apikey

import (
	"context"
	"fmt"
	"time"

	goredis "github.com/redis/go-redis/v9"
)

// These are the start of a revocation mark's name and how long a mark lives.
const (
	revokedPrefix = "apikey:revoked:"
	RevokedTTL    = 5 * time.Minute
)

// Revocations reads and writes revocation marks on the business Redis.
type Revocations struct {
	rdb goredis.UniversalClient
}

// NewRevocations returns revocation marks kept on rdb, the business Redis without a namespace.
func NewRevocations(rdb goredis.UniversalClient) *Revocations {
	return &Revocations{rdb: rdb}
}

// MarkRevoked marks each key id as revoked for RevokedTTL; marking a key again only restarts its mark.
func (r *Revocations) MarkRevoked(ctx context.Context, keyIDs ...string) error {
	if len(keyIDs) == 0 {
		return nil
	}
	_, err := r.rdb.Pipelined(ctx, func(p goredis.Pipeliner) error {
		for _, id := range keyIDs {
			p.Set(ctx, revokedPrefix+id, "1", RevokedTTL)
		}
		return nil
	})
	if err != nil {
		return fmt.Errorf("apikey: marking keys revoked: %w", err)
	}
	return nil
}

// Revoked reports whether the key id was revoked within RevokedTTL; an error means it cannot tell.
func (r *Revocations) Revoked(ctx context.Context, keyID string) (bool, error) {
	n, err := r.rdb.Exists(ctx, revokedPrefix+keyID).Result()
	if err != nil {
		return false, fmt.Errorf("apikey: reading revocation mark: %w", err)
	}
	return n > 0, nil
}
