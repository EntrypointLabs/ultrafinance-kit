// Security events: things worth keeping in the platform trail that no signed-in change describes, such as failed
// sign-ins, lockouts and rate limits being hit. An attacker can cause as many of these as they like, so each kind is
// recorded at most once per key (usually the event, the route and the address) per window, decided by a throttle
// that every replica shares.

package audit

import (
	"context"
	"fmt"
	"time"

	"github.com/uptrace/bun"
)

// These are the actions of the security events the services record.
const (
	ActionAuthFailed  = "security.auth_failed"
	ActionLockedOut   = "security.locked_out"
	ActionRateLimited = "security.rate_limited"
	ActionMFAFailed   = "security.mfa_failed"
	ActionDenied      = "security.access_denied"
)

// Throttle reports whether this is the first use of key inside its window.
type Throttle func(ctx context.Context, key string, window time.Duration) (bool, error)

// Security writes security events to the platform trail, at most once per key per window.
type Security struct {
	DB     *bun.DB
	First  Throttle
	Window time.Duration
}

// Record writes one security event about target, with an optional reason, in its own transaction, unless one with the same key was written in the window.
func (s Security) Record(ctx context.Context, key, action, reason, targetType, targetID string) error {
	if s.DB == nil {
		return nil
	}
	if s.First != nil {
		first, err := s.First(ctx, action+"|"+key, s.Window)
		if err != nil {
			return fmt.Errorf("audit: throttle security event: %w", err)
		}
		if !first {
			return nil
		}
	}
	actor := Actor{Type: ActorSystem, ID: "security"}
	return s.DB.RunInTx(ctx, nil, func(ctx context.Context, tx bun.Tx) error {
		return Record(ctx, tx, Platform(actor, action, targetType, targetID).Because(reason))
	})
}
