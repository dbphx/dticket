// Package inventory is the anti-oversell core (spec 01 §3, 07 §1, §5): holds, conversion to sold, release,
// late reacquire and invariants. Every function runs in the caller's transaction (orders opens it, takes
// catalog.LockForSale and its own orders / payment_attempt locks first, then calls in here) and never
// BEGINs, never locks event / show / orders. Inside, the lock order is fixed for every path:
//
//	customer_show_quota → hold → ticket_type / ticket_type_bucket (↑ id, bucket_no) → show_seat (↑ id)
//
// Correctness comes from conditional UPDATEs under READ COMMITTED (EvalPlanQual re-checks the WHERE on the
// latest row version), with the CHECK constraints ticket_type_no_oversell / ticket_type_bucket_no_oversell
// as the last net. A seat has one show_seat row per show, so it has at most one owner (CHECK status = 'held'
// ⇔ hold_id, status = 'sold' ⇔ order_id). The buying path takes seats with FOR UPDATE SKIP LOCKED and never
// waits on show_seat: overlapping seat sets cannot deadlock, a locked seat counts as taken (SEAT_UNAVAILABLE).
// Release / convert / reacquire lock their seats ↑ id and wait (they own those seats, or run on the rare
// late-payment path).
package inventory

import (
	"context"
	"time"

	"github.com/jackc/pgx/v5"
)

// Item is one line of a hold request: Qty GA tickets, or Qty best-available seats of a SEATED type (01 §3.7).
type Item struct {
	TicketTypeID string
	Qty          int
}

// HoldRequest is createHold's input (01 §3.2). Limit is the per-customer-per-show ticket limit computed by
// orders: coalesce(show.max_tickets_per_customer, event.max_tickets_per_customer_per_show).
type HoldRequest struct {
	OrderID, ShowID, CustomerID string
	Items                       []Item
	SeatIDs                     []string // show_seat ids chosen on the map (deduped; all of ShowID)
	TTL                         time.Duration
	Limit                       int
}

// HeldItem is one ticket of a hold; orders copies each into an order_item.
type HeldItem struct {
	TicketTypeID string
	ShowSeatID   *string
	SeatLabel    *string
	UnitPrice    int64
}

// Hold is createHold's result.
type Hold struct {
	ID        string
	ExpiresAt time.Time
	Items     []HeldItem
}

// ReacquireItem is one order_item of a late-paid order (01 §3.5 reacquire).
type ReacquireItem struct {
	TicketTypeID string
	ShowSeatID   *string
}

// pgxQuerier is what CheckInvariants needs: a pool, a conn or a tx.
type pgxQuerier interface {
	Query(ctx context.Context, sql string, args ...any) (pgx.Rows, error)
}

// line is one hold_line joined with its ticket type, in lock order.
type line struct {
	TicketTypeID string
	Qty          int
	BucketNo     int
	Mode         string
	Buckets      int
}

// holdLines reads a hold's lines (no lock: the caller holds the hold row) sorted by (ticket_type_id, bucket_no).
func holdLines(ctx context.Context, tx pgx.Tx, holdID string) ([]line, error) {
	rows, err := tx.Query(ctx, `SELECT l.ticket_type_id::text, l.qty, l.bucket_no, tt.mode::text, tt.inventory_buckets
      FROM hold_line l JOIN ticket_type tt ON tt.id = l.ticket_type_id
     WHERE l.hold_id = $1 ORDER BY l.ticket_type_id, l.bucket_no`, holdID)
	if err != nil {
		return nil, err
	}
	return pgx.CollectRows(rows, func(r pgx.CollectableRow) (line, error) {
		var l line
		return l, r.Scan(&l.TicketTypeID, &l.Qty, &l.BucketNo, &l.Mode, &l.Buckets)
	})
}

// lockQuota takes the customer_show_quota row FOR UPDATE: first lock of every inventory path (01 §3.3).
func lockQuota(ctx context.Context, tx pgx.Tx, showID, customerID string) error {
	_, err := tx.Exec(ctx, `SELECT 1 FROM customer_show_quota WHERE show_id = $1 AND customer_id = $2 FOR UPDATE`,
		showID, customerID)
	return err
}
