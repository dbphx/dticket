package pg

// The carried-buyer projection (plan services-split Task 13, #26): waitingroom.carried_order, written from
// commerce's order events (dticket.commerce.order.v1, consumer group waitingroom.orders) and read by
// CarriedOrders. order.created inserts the order PENDING_PAYMENT with its event, admission jti and hold expiry;
// order.paid / order.cancelled / order.expired set the final status (a tombstone when order.created was never
// seen, so a late or replayed order.created cannot revive it). Every write is idempotent: a redelivered record
// changes nothing, so the consumer needs no inbox.

import (
	"context"
	"fmt"
	"time"

	"github.com/jackc/pgx/v5/pgconn"
)

// CarriedPending is the status of a live carried_order row (an order still waiting for payment).
const CarriedPending = "PENDING_PAYMENT"

// CarriedRetention is how long a row stays after its last change (longer than the order topic's 7 days, so a
// replayed record of a deleted row is older than anything the topic still holds).
const CarriedRetention = 8 * 24 * time.Hour

// Execer is a pool or a transaction.
type Execer interface {
	Exec(ctx context.Context, sql string, args ...any) (pgconn.CommandTag, error)
}

// CarriedCreated is what order.created tells the projection. Jti "" = no admission.
type CarriedCreated struct {
	OrderID, EventID, Jti string
	HoldExpiresAt         time.Time
}

// ApplyCarriedCreated inserts the order as PENDING_PAYMENT unless a row exists (a redelivery, or the order
// already ended: its tombstone wins).
func ApplyCarriedCreated(ctx context.Context, db Execer, c CarriedCreated) error {
	var jti any
	if c.Jti != "" {
		jti = c.Jti
	}
	_, err := db.Exec(ctx, `INSERT INTO waitingroom.carried_order (order_id, event_id, admission_jti, expires_at, status)
      VALUES ($1, $2, $3, $4, $5) ON CONFLICT (order_id) DO NOTHING`, c.OrderID, c.EventID, jti, c.HoldExpiresAt, CarriedPending)
	if err != nil {
		return fmt.Errorf("carried order %s: %w", c.OrderID, err)
	}
	return nil
}

// ApplyCarriedEnded records that the order left the checkout (status PAID, CANCELLED or EXPIRED). A row
// order.created never wrote becomes a tombstone (event unknown unless given, expiry now).
func ApplyCarriedEnded(ctx context.Context, db Execer, orderID, eventID, status string) error {
	if status == CarriedPending {
		return fmt.Errorf("carried order %s: %s is not an end status", orderID, status)
	}
	var ev any
	if eventID != "" {
		ev = eventID
	}
	_, err := db.Exec(ctx, `INSERT INTO waitingroom.carried_order (order_id, event_id, expires_at, status)
      VALUES ($1, $2, now(), $3)
      ON CONFLICT (order_id) DO UPDATE SET status = EXCLUDED.status, updated_at = now()
        WHERE carried_order.status = $4`, orderID, ev, status, CarriedPending)
	if err != nil {
		return fmt.Errorf("carried order %s: %w", orderID, err)
	}
	return nil
}

// CleanupCarried deletes the rows past CarriedRetention: ended ones, and pending ones whose hold expired (the
// order.expired that ends them is due long before). Returns the rows deleted.
func CleanupCarried(ctx context.Context, db Execer) (int64, error) {
	tag, err := db.Exec(ctx, `DELETE FROM waitingroom.carried_order
      WHERE updated_at < now() - make_interval(secs => $1::double precision)
        AND (status <> $2 OR expires_at < now())`, CarriedRetention.Seconds(), CarriedPending)
	if err != nil {
		return 0, err
	}
	return tag.RowsAffected(), nil
}

// carriedProjSQL: the live rows of one event by the partial index carried_order_live (event_id, expires_at)
// WHERE status = 'PENDING_PAYMENT'; the admission check is a primary-key probe of waiting_room_admission per
// row with a jti (uuid = uuid). Same result as carriedEventSQL (commerce's tables) for the same orders.
var carriedProjSQL = fmt.Sprintf(`SELECT c.order_id::text, floor(extract(epoch FROM c.expires_at) * 1000)::bigint
     FROM waitingroom.carried_order c
     WHERE c.event_id = $1::uuid AND c.status = 'PENDING_PAYMENT' AND c.expires_at > now()
       -- carried unless its jti is a LIVE admission of the CURRENT session (see carriedEventSQL)
       AND (c.admission_jti IS NULL OR NOT EXISTS (
         SELECT 1 FROM waiting_room_admission a
         WHERE a.jti = c.admission_jti AND a.session_id = $2::uuid
           AND a.released_at IS NULL AND a.revoked_at IS NULL AND a.expires_at > now()))
     ORDER BY c.expires_at DESC
     LIMIT %d`, MaxCarried)
