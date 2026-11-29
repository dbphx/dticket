package kafkax

import (
	"context"
	"fmt"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
)

// Inbox records that consumer handled eventID (dt-event-id) in tx, the transaction of the effect: fresh is
// false when the row already exists (a redelivery, a DLQ replay, a duplicate publish), and the handler then
// skips the effect. Because the row commits or rolls back with the effect, a crash before the commit leaves
// nothing behind and the redelivered record is handled again.
//
// Table (the schema's own, through search_path): inbox(consumer text, event_id uuid, received_at
// timestamptz DEFAULT now(), PRIMARY KEY (consumer, event_id)); created by the outbox v2 migration.
//
// An empty or malformed eventID (a record without a valid dt-event-id) is an error wrapping ErrPermanent:
// retrying cannot fix it, so the record goes straight to the DLQ (or blocks a blocking group).
func Inbox(ctx context.Context, tx pgx.Tx, consumer, eventID string) (fresh bool, err error) {
	if _, err := uuid.Parse(eventID); err != nil {
		return false, fmt.Errorf("inbox %s: %s %q is not a uuid: %w", consumer, HeaderEventID, eventID, ErrPermanent)
	}
	tag, err := tx.Exec(ctx,
		`INSERT INTO inbox (consumer, event_id) VALUES ($1, $2::uuid) ON CONFLICT (consumer, event_id) DO NOTHING`,
		consumer, eventID)
	if err != nil {
		return false, err
	}
	return tag.RowsAffected() == 1, nil
}
