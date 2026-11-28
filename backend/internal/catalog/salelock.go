package catalog

import (
	"context"
	"errors"

	"github.com/jackc/pgx/v5"
)

// ErrSalesClosed: the event is not on sale or the show is not scheduled (SALES_CLOSED, spec 01 §5.4).
var ErrSalesClosed = errors.New("sales closed")

// SaleState is the status pair LockForSale read under its locks.
type SaleState struct {
	EventID, EventStatus, ShowStatus string
	// Stopped: staff stopped the sale ("Hết vé", event.sale_stopped_at set; the event shows SOLD_OUT). New
	// holds are refused (reason STOPPED); like a paused ticket type it does not block paying an existing hold.
	Stopped bool
}

// Closed reports a sale cancelled after holds were taken (07 §3.3): the event or the show is CANCELLED. A
// payment for such a hold never makes the order PAID (payments.Apply refunds it). Other states that stop
// new holds (not yet on sale, ENDED, a paused ticket type) do not block paying an existing hold.
func (s SaleState) Closed() bool {
	return s.EventStatus == "CANCELLED" || s.ShowStatus == "CANCELLED"
}

// LockForSale is the first step of the hold transaction and of payments.Apply (spec 07 §5, C1): it takes
// the event row, then the show row, FOR SHARE, in the global lock order
//
//	event → show → orders → payment_attempt → customer_show_quota → hold → ticket_type/bucket → show_seat → …
//
// and checks their status under those locks. An admin cancel / pause locks the same rows FOR UPDATE
// (internal/catalogadmin: event → show → ticket_type), so it waits for holds in flight and every hold after
// it sees the cancellation. Holds share the lock with each other: no contention between buyers.
//
// Callers: orders create (before inventory.CreateHold), cancel and hold expiry (before orders FOR UPDATE),
// and payments.Apply.
func LockForSale(ctx context.Context, tx pgx.Tx, showID string) (SaleState, error) {
	var st SaleState
	err := tx.QueryRow(ctx, `SELECT event_id::text FROM show WHERE id = $1`, showID).Scan(&st.EventID)
	if errors.Is(err, pgx.ErrNoRows) {
		return st, ErrSalesClosed
	}
	if err != nil {
		return st, err
	}
	if err := tx.QueryRow(ctx, `SELECT status::text, sale_stopped_at IS NOT NULL FROM event WHERE id = $1 FOR SHARE`,
		st.EventID).Scan(&st.EventStatus, &st.Stopped); err != nil {
		return st, err
	}
	if err := tx.QueryRow(ctx, `SELECT status::text FROM show WHERE id = $1 FOR SHARE`, showID).Scan(&st.ShowStatus); err != nil {
		return st, err
	}
	if (st.EventStatus != "ON_SALE" && st.EventStatus != "SOLD_OUT") || st.ShowStatus != "SCHEDULED" || st.Stopped {
		return st, ErrSalesClosed
	}
	return st, nil
}
