package orders

import (
	"context"
	"errors"

	"github.com/jackc/pgx/v5"
)

// Status is order_status (02 §3.2). FULFILLED is unused here: ticket issuance (spec 03) is out of scope,
// orders stop at PAID.
type Status string

const (
	StatusPendingPayment    Status = "PENDING_PAYMENT"
	StatusPaid              Status = "PAID"
	StatusFulfilled         Status = "FULFILLED"
	StatusExpired           Status = "EXPIRED"
	StatusCancelled         Status = "CANCELLED"
	StatusPartiallyRefunded Status = "PARTIALLY_REFUNDED"
	StatusRefunded          Status = "REFUNDED"
)

// Actor is order_status_history.actor_type.
type Actor string

const (
	ActorSystem   Actor = "SYSTEM"
	ActorCustomer Actor = "CUSTOMER"
	ActorStaff    Actor = "STAFF"
	ActorProvider Actor = "PROVIDER"
)

// History reasons (02 §1.4).
const (
	ReasonCreated        = "CREATED"
	ReasonHoldExpired    = "HOLD_EXPIRED"
	ReasonCustomerCancel = "CUSTOMER_CANCEL"
)

// Transition is the order state machine's only write (02 §3.2): UPDATE orders … WHERE status = ANY(from)
// plus an order_status_history row, in the caller's tx, which MUST hold orders FOR UPDATE (LockOrder).
// false = the order was not in any of from (nothing written): concurrent deliveries are no-ops (07 §4.4).
// The actor is SYSTEM; TransitionBy names another.
func Transition(ctx context.Context, tx pgx.Tx, orderID string, from []Status, to Status, reason string) (bool, error) {
	return TransitionBy(ctx, tx, orderID, from, to, reason, ActorSystem, nil)
}

// TransitionBy is Transition with an actor and optional history metadata (e.g. {attemptId}). The caller
// MUST hold the order row FOR UPDATE (LockOrder, after catalog.LockForSale): the history row's from_status
// is read in the same statement and is only exact under that lock.
func TransitionBy(ctx context.Context, tx pgx.Tx, orderID string, from []Status, to Status, reason string,
	actor Actor, metadata map[string]any) (bool, error) {
	fs := make([]string, len(from))
	for i, f := range from {
		fs[i] = string(f)
	}
	var prev string
	err := tx.QueryRow(ctx, `WITH prev AS (SELECT status FROM orders WHERE id = $1 AND status::text = ANY($2::text[]))
      UPDATE orders o SET status = $3::order_status, version = o.version + 1, updated_at = now(),
             paid_at      = CASE WHEN $3 = 'PAID'      THEN coalesce(o.paid_at, now())      ELSE o.paid_at END,
             expired_at   = CASE WHEN $3 = 'EXPIRED'   THEN now() ELSE o.expired_at END,
             cancelled_at = CASE WHEN $3 = 'CANCELLED' THEN now() ELSE o.cancelled_at END,
             fulfilled_at = CASE WHEN $3 = 'FULFILLED' THEN now() ELSE o.fulfilled_at END
        FROM prev WHERE o.id = $1 AND o.status::text = ANY($2::text[])
      RETURNING prev.status::text`, orderID, fs, string(to)).Scan(&prev)
	if errors.Is(err, pgx.ErrNoRows) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	var meta any
	if metadata != nil {
		meta = metadata
	}
	if _, err := tx.Exec(ctx, `INSERT INTO order_status_history (order_id, from_status, to_status, reason, actor_type, metadata)
      VALUES ($1, $2::order_status, $3::order_status, $4, $5, $6)`, orderID, prev, string(to), reason, string(actor), meta); err != nil {
		return false, err
	}
	return true, nil
}
