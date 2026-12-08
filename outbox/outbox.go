// Package outbox adds a message to an app's outbox table in the caller's transaction. The payload is stored as JSON,
// and the insert does nothing when a row with the same app, topic and dedupe key already exists, so a retried change
// never queues a second message.
package outbox

import (
	"context"
	"encoding/json"
	"fmt"
	"time"

	"github.com/google/uuid"
	"github.com/uptrace/bun"
)

// Row is one row of the outbox table: one queued message for one app.
type Row struct {
	bun.BaseModel `bun:"table:outbox,alias:outbox"`

	AppID       int             `bun:"app_id,pk"`
	ID          uuid.UUID       `bun:"id,pk,nullzero,default:uuidv7()"`
	Topic       string          `bun:"topic"`
	DedupeKey   string          `bun:"dedupe_key"`
	Payload     json.RawMessage `bun:"payload,type:jsonb"`
	AvailableAt time.Time       `bun:"available_at,nullzero,default:now()"`
	Attempts    int             `bun:"attempts"`
	LeasedUntil *time.Time      `bun:"leased_until"`
	DoneAt      *time.Time      `bun:"done_at"`
	LastError   *string         `bun:"last_error"`
	CreatedAt   time.Time       `bun:"created_at,nullzero,default:now()"`
}

// Enqueue adds a message to the app's queue inside the caller's transaction; the same topic and dedupe key is only queued once.
func Enqueue(ctx context.Context, tx bun.IDB, appID int, topic, dedupeKey string, payload any) error {
	raw, err := json.Marshal(payload)
	if err != nil {
		return fmt.Errorf("outbox: encode %s: %w", topic, err)
	}
	row := Row{AppID: appID, ID: uuid.Must(uuid.NewV7()), Topic: topic, DedupeKey: dedupeKey, Payload: raw}
	if _, err := tx.NewInsert().Model(&row).On("conflict (app_id, topic, dedupe_key) do nothing").Exec(ctx); err != nil {
		return fmt.Errorf("outbox: enqueue %s: %w", topic, err)
	}
	return nil
}
