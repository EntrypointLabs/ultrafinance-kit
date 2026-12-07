// Applies a service's migrations safely when several replicas start at once. Migrate takes a named Postgres
// advisory lock and waits for it, so replicas queue instead of failing; under the lock it creates the bun records
// tables, clears any lock row a crashed run of bun's table lock left behind, applies what is pending and then runs
// an optional follow-up such as seeding reference rows. A replica that waited only repeats the follow-up.

package postgres

import (
	"context"
	"fmt"

	"github.com/uptrace/bun"
	"github.com/uptrace/bun/migrate"

	"github.com/EntrypointLabs/ultrafinance-kit/lock"
)

// Migrate applies the migrator's pending files and then runs after, all while holding the named advisory lock.
func Migrate(ctx context.Context, db *bun.DB, name string, m *migrate.Migrator, after func(context.Context) error) (*migrate.MigrationGroup, error) {
	var group *migrate.MigrationGroup
	err := lock.Advisory(ctx, db, name, func(ctx context.Context) error {
		if err := m.Init(ctx); err != nil {
			return fmt.Errorf("migrations: init: %w", err)
		}
		if err := m.Unlock(ctx); err != nil {
			return fmt.Errorf("migrations: clear stale lock: %w", err)
		}
		var err error
		if group, err = m.Migrate(ctx); err != nil {
			return fmt.Errorf("migrations: %w", err)
		}
		if after == nil {
			return nil
		}
		return after(ctx)
	})
	return group, err
}
