// Package outbox writes domain events into the outbox table inside the caller's business tx.
package outbox

import (
	"context"
	"encoding/json"
	"fmt"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
)

// Add inserts one outbox row (UUIDv7 id) in tx. Consumers read payload keys such as customerId.
func Add(ctx context.Context, tx pgx.Tx, aggregate, typ string, payload any) error {
	b, err := json.Marshal(payload)
	if err != nil {
		return fmt.Errorf("outbox marshal: %w", err)
	}
	id, err := uuid.NewV7()
	if err != nil {
		return err
	}
	_, err = tx.Exec(ctx, `INSERT INTO outbox (id, aggregate, type, payload) VALUES ($1,$2,$3,$4)`,
		id, aggregate, typ, string(b))
	return err
}
