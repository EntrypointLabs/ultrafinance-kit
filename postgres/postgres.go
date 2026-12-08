// Package postgres opens the bun connection pool every UltraFinance service uses and runs its migrations.
package postgres

import (
	"cmp"
	"context"
	"crypto/tls"
	"database/sql"
	"errors"
	"fmt"
	"slices"

	"github.com/uptrace/bun"
	"github.com/uptrace/bun/dialect/pgdialect"
	"github.com/uptrace/bun/driver/pgdriver"
	"go.uber.org/zap"

	"github.com/EntrypointLabs/ultrafinance-kit/pqtls"
)

// DB is a ready-to-use Postgres connection pool.
type DB struct {
	*bun.DB
}

// options holds the optional settings chosen when opening the database.
type options struct {
	logger   *zap.Logger
	logQuery bool
}

// Option changes one optional setting when opening the database.
type Option func(*options)

// WithQueryLogger turns on query logging with the given logger, or a silent one if it is nil.
func WithQueryLogger(logger *zap.Logger) Option {
	return func(o *options) {
		o.logger = cmp.Or(logger, zap.NewNop())
	}
}

// WithQueryText also writes the full query text into the query logs.
func WithQueryText() Option {
	return func(o *options) {
		o.logQuery = true
	}
}

// New checks the config, opens a connection pool to Postgres and makes sure the database answers.
func New(ctx context.Context, cfg Config, opts ...Option) (*DB, error) {
	cfg = cfg.withDefaults()
	if err := cfg.validate(); err != nil {
		return nil, err
	}
	o := options{}
	for _, opt := range opts {
		opt(&o)
	}

	connector := pgdriver.NewConnector(
		pgdriver.WithDSN(cfg.DSN()),
		pgdriver.WithDialTimeout(cfg.DialTimeout),
		pgdriver.WithReadTimeout(cfg.ReadTimeout),
		pgdriver.WithWriteTimeout(cfg.WriteTimeout),
		withHybridGroups,
	)
	sqldb := sql.OpenDB(connector)
	sqldb.SetMaxOpenConns(cfg.MaxOpenConns)
	sqldb.SetMaxIdleConns(cfg.MaxIdleConns)
	sqldb.SetConnMaxLifetime(cfg.ConnMaxLifetime)
	sqldb.SetConnMaxIdleTime(cfg.ConnMaxIdleTime)

	db := bun.NewDB(sqldb, pgdialect.New())
	if o.logger != nil {
		db = db.WithQueryHook(&queryHook{logger: o.logger, logQuery: o.logQuery})
	}

	if err := db.PingContext(ctx); err != nil {
		return nil, errors.Join(fmt.Errorf("postgres: ping %s: %w", cfg, err), db.Close())
	}
	return &DB{DB: db}, nil
}

// withHybridGroups offers the hybrid post-quantum key exchange groups on whatever TLS setting the sslmode produced.
func withHybridGroups(c *pgdriver.Config) {
	if c.TLSConfig != nil {
		c.TLSConfig.MinVersion = tls.VersionTLS12
		c.TLSConfig.CurvePreferences = slices.Clone(pqtls.Groups)
	}
}

// Health checks that the database is reachable and answering.
func (db *DB) Health(ctx context.Context) error {
	if err := db.PingContext(ctx); err != nil {
		return fmt.Errorf("postgres: ping: %w", err)
	}
	return nil
}
