package postgres

import (
	"context"
	"database/sql"
	"errors"
	"time"

	"github.com/uptrace/bun"
	"github.com/uptrace/bun/schema"
	"go.uber.org/zap"
)

// queryHook writes a log line after every database query.
type queryHook struct {
	logger   *zap.Logger
	logQuery bool
}

// BeforeQuery does nothing before a query runs and passes the context through.
func (h *queryHook) BeforeQuery(ctx context.Context, _ *bun.QueryEvent) context.Context {
	return ctx
}

// AfterQuery logs how long a query took and logs it as an error if it failed for a reason other than no rows.
func (h *queryHook) AfterQuery(_ context.Context, event *bun.QueryEvent) {
	fields := []zap.Field{
		zap.String("operation", event.Operation()),
		zap.Duration("duration", time.Since(event.StartTime)),
	}
	if h.logQuery {
		fields = append(fields, zap.String("query", queryText(event)))
	}
	if event.Err != nil && !errors.Is(event.Err, sql.ErrNoRows) {
		h.logger.Error("postgres query failed", append(fields, zap.Error(event.Err))...)
		return
	}
	h.logger.Debug("postgres query", fields...)
}

// queryText returns a query's text with placeholders where its values were, so logs never carry the data it sent.
func queryText(event *bun.QueryEvent) string {
	if event.IQuery == nil {
		return event.QueryTemplate
	}
	text, err := event.IQuery.AppendQuery(schema.NewNopQueryGen(), nil)
	if err != nil {
		return event.Operation()
	}
	return string(text)
}
