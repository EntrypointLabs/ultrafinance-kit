// Lists the websites a browser may call the API from on behalf of the businesses: every website a live publishable
// key may be used on, taken as the key's own list narrowed by its app's list. The list is read again at most every
// refresh interval and shared by every request; if the database cannot be read, the last list is kept.

package apikey

import (
	"context"
	"sync"
	"time"

	"github.com/gin-gonic/gin"
	"github.com/uptrace/bun"
	"go.uber.org/zap"

	"github.com/EntrypointLabs/ultrafinance-kit/logger"
	"github.com/EntrypointLabs/ultrafinance-kit/middleware"
)

// Origins keeps the websites browsers may call from; its Allowed method fits middleware.CORSConfig.Resolve.
type Origins struct {
	db      bun.IDB
	refresh time.Duration
	mu      sync.Mutex
	list    []string
	readAt  time.Time
}

// NewOrigins returns a list of business websites that is read from the database at most once per refresh.
func NewOrigins(db bun.IDB, refresh time.Duration) *Origins {
	return &Origins{db: db, refresh: refresh}
}

// Allowed reports whether some live publishable key may be used from origin; each key's own check still runs on the request.
func (o *Origins) Allowed(c *gin.Context, origin string) bool {
	return middleware.IsOriginAllowed(origin, o.current(c.Request.Context()))
}

// current returns the list, reading it again when it is older than the refresh interval.
func (o *Origins) current(ctx context.Context) []string {
	o.mu.Lock()
	defer o.mu.Unlock()
	if time.Since(o.readAt) < o.refresh {
		return o.list
	}
	o.readAt = time.Now()
	var list []string
	err := o.db.NewSelect().
		TableExpr("api_key AS k").
		Join("JOIN app AS a ON a.app_id = k.app_id").
		Join("CROSS JOIN unnest(k.allowed_origins) AS o(origin)").
		ColumnExpr("DISTINCT o.origin").
		Where("k.kind = ?", KindPublishable).
		Where("k.revoked_at is null").
		Where("k.expires_at is null or k.expires_at > now()").
		Where("a.status in (?, ?)", appStatusLive, appStatusDraft).
		Where("a.allowed_origins is null or o.origin = any(a.allowed_origins)").
		Scan(ctx, &list)
	if err != nil {
		logger.FromContext(ctx).Warn("business websites not refreshed; keeping the last list", zap.Error(err))
		return o.list
	}
	o.list = list
	return o.list
}
