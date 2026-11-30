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
	// Stopped: staff stopped the sale ("Hết vé"; catalog: event.sale_stopped_at set, the event shows SOLD_OUT;
	// projection: sale_event.sale_stopped). New holds are refused (reason STOPPED); like a paused ticket type it
	// does not block paying an existing hold.
	Stopped bool
	// Started: the show's starts_at has passed (a late payment is refunded, payments.late).
	Started bool
}

// Closed reports a sale cancelled after holds were taken (07 §3.3): the event or the show is CANCELLED. A
// payment for such a hold never makes the order PAID (payments.Apply refunds it). Other states that stop
// new holds (not yet on sale, ENDED, a paused ticket type) do not block paying an existing hold.
func (s SaleState) Closed() bool {
	return s.EventStatus == "CANCELLED" || s.ShowStatus == "CANCELLED"
}

// open reports whether new holds are taken: event ON_SALE / SOLD_OUT, show SCHEDULED, sale not stopped.
func (s SaleState) open() bool {
	return (s.EventStatus == "ON_SALE" || s.EventStatus == "SOLD_OUT") && s.ShowStatus == "SCHEDULED" && !s.Stopped
}

// SaleLocker is the first step of the hold transaction and of payments.Apply (spec 07 §5, C1): it takes the
// sale's event row, then its show row, FOR SHARE, in the global lock order
//
//	sale_event → sale_show → orders → payment_attempt → customer_show_quota → hold → ticket_type/bucket → show_seat → …
//
// and checks their status under those locks (ErrSalesClosed when new holds are refused; the state is returned
// either way). The writers of the sale state lock the same rows FOR UPDATE, so they wait for holds in flight
// and every hold after them sees the change. Holds share the lock with each other: no contention between buyers.
//
// Callers: orders create (before inventory.CreateHold), cancel, hold expiry and the cancel job (before orders
// FOR UPDATE), and payments (attempt, Apply, refund).
type SaleLocker interface {
	LockForSale(ctx context.Context, tx pgx.Tx, showID string) (SaleState, error)
}

// SaleSource is SALE_STATE_SOURCE: which rows the sale paths (holds, orders, payments, the guard's show →
// event lookup) read. It is itself a SaleLocker.
//   - SaleFromProjection (the default; the zero value): commerce's commerce.sale_event / sale_show, whose sale
//     state commerce's SaleStateService owns (internal/orders/saleproj) and whose descriptive columns are
//     catalog's snapshots.
//   - SaleFromCatalog (the rollback): catalog's event / show tables.
type SaleSource string

const (
	SaleFromProjection SaleSource = "projection"
	SaleFromCatalog    SaleSource = "catalog"
)

// Projection reports whether s reads commerce's sale projection (anything but catalog: the zero value too).
func (s SaleSource) Projection() bool { return s != SaleFromCatalog }

// LockForSale implements SaleLocker with the locker of s.
func (s SaleSource) LockForSale(ctx context.Context, tx pgx.Tx, showID string) (SaleState, error) {
	if s.Projection() {
		return projectionLocker{}.LockForSale(ctx, tx, showID)
	}
	return catalogTablesLocker{}.LockForSale(ctx, tx, showID)
}

// catalogTablesLocker locks catalog's event, then show FOR SHARE. An admin cancel / pause locks the same rows
// FOR UPDATE (internal/catalogadmin: event → show → ticket_type). Since the catalog extraction (Task 12) those
// rows are in schema catalog, read across the schemas on purpose: commerce's role needs
// ops/grant-catalog-to-commerce.sql (SELECT, and UPDATE (id) for the row lock).
type catalogTablesLocker struct{}

func (catalogTablesLocker) LockForSale(ctx context.Context, tx pgx.Tx, showID string) (SaleState, error) {
	var st SaleState
	err := tx.QueryRow(ctx, `SELECT event_id::text FROM catalog.show WHERE id = $1`, showID).Scan(&st.EventID)
	if errors.Is(err, pgx.ErrNoRows) {
		return st, ErrSalesClosed
	}
	if err != nil {
		return st, err
	}
	if err := tx.QueryRow(ctx, `SELECT status::text, sale_stopped_at IS NOT NULL FROM catalog.event WHERE id = $1 FOR SHARE`,
		st.EventID).Scan(&st.EventStatus, &st.Stopped); err != nil {
		return st, err
	}
	if err := tx.QueryRow(ctx, `SELECT status::text, starts_at <= now() FROM catalog.show WHERE id = $1 FOR SHARE`, showID).
		Scan(&st.ShowStatus, &st.Started); err != nil {
		return st, err
	}
	if !st.open() {
		return st, ErrSalesClosed
	}
	return st, nil
}

// projectionLocker locks commerce's sale_event, then sale_show FOR SHARE (unqualified: commerce's search_path) (SaleStateService's commands
// and ApplyEventState lock them FOR UPDATE in the same order). The show's event_id is read without a lock in
// the event's statement (it never changes); both statements go in one batch (one round trip) and run in
// order. A placeholder row (version 0, status NULL: a command touched an event or show before its first
// snapshot) has status "" and is not on sale.
type projectionLocker struct{}

func (projectionLocker) LockForSale(ctx context.Context, tx pgx.Tx, showID string) (SaleState, error) {
	var st SaleState
	b := &pgx.Batch{}
	b.Queue(`SELECT id::text, coalesce(status, ''), sale_stopped, cancelled FROM sale_event
      WHERE id = (SELECT event_id FROM sale_show WHERE id = $1) FOR SHARE`, showID)
	b.Queue(`SELECT coalesce(status, ''), coalesce(starts_at <= now(), false) FROM sale_show WHERE id = $1 FOR SHARE`, showID)
	br := tx.SendBatch(ctx, b)
	var cancelled bool
	err := br.QueryRow().Scan(&st.EventID, &st.EventStatus, &st.Stopped, &cancelled)
	if err == nil {
		err = br.QueryRow().Scan(&st.ShowStatus, &st.Started)
	}
	if cerr := br.Close(); err == nil {
		err = cerr
	}
	if errors.Is(err, pgx.ErrNoRows) { // no such show (or its event row is missing): never on sale
		return SaleState{}, ErrSalesClosed
	}
	if err != nil {
		return st, err
	}
	if cancelled { // the flag is the command's; status follows it, but the flag decides
		st.EventStatus = "CANCELLED"
	}
	if !st.open() {
		return st, ErrSalesClosed
	}
	return st, nil
}
