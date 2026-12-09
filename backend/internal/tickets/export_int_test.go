//go:build int

package tickets

import (
	"context"
	"fmt"
	"time"

	"github.com/jackc/pgx/v5"

	eventsv1 "github.com/dticket/backend/gen/dticket/events/v1"
)

// AcceptInProcess hands a paid order to ticketing inside tx without Kafka, for the tests (the monolith's
// TICKETING_MODE=inprocess hand-over, removed with database-per-service): snapshot is the order.paid snapshot
// (its JSON), v the version of that order.paid's outbox row; the tickets.issue job is queued at once, as the
// order consumer does.
func AcceptInProcess(ctx context.Context, tx pgx.Tx, snapshot []byte, v Version, now time.Time) error {
	var snap eventsv1.OrderSnapshot
	if err := unmarshal.Unmarshal(snapshot, &snap); err != nil {
		return fmt.Errorf("tickets: in-process snapshot: %w", err)
	}
	return acceptPaid(ctx, tx, Schema, &snap, v, now, nil)
}
