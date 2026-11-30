// Package saleproj is commerce's sale state of catalog events (plan services-split Task 9; "Controller
// rulings": commerce owns sale state): the rows commerce.sale_event and commerce.sale_show.
//
// Two writers, two kinds of columns:
//   - Commands (command.go, SaleStateService): stop, resume, cancel event, cancel show. Catalog calls them
//     before it changes its own rows. They own sale_event.sale_stopped, sale_event.cancelled (with status
//     CANCELLED) and sale_show.status CANCELLED, and queue orders.cancel_show.
//   - ApplyEventState (this file; the Kafka consumer group commerce.catalog-projection, consumer.go, and
//     SaleControlService.ApplyEventState): catalog.event.state snapshots, version guarded. They write the
//     descriptive columns only (title, slug, limits, show times, venue, view box, and the non-cancelled
//     statuses) and never the sale state of an existing row.
//
// Lock order (plan "Lock order"): sale_event → sale_show (↑ id), FOR UPDATE under lock_timeout 5 s; holds
// lock them FOR SHARE (catalog.SaleSource, SALE_STATE_SOURCE=projection, the default since Task 10), so both
// writers wait for holds in flight. Catalog's admin routes push each snapshot after their commit
// (SaleControlService.ApplyEventState); the Kafka consumer applies the same snapshot later (already_applied).
// The drift job (drift.go) compares these rows with the catalog tables.
package saleproj

import (
	"context"
	"encoding/json"
	"errors"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"

	eventsv1 "github.com/dticket/backend/gen/dticket/events/v1"
)

// LockTimeout bounds every lock wait of a sale state write (buyers' holds keep the rows FOR SHARE). A
// timeout is 55P03: catalog's admin route answers 503 ADMIN_BUSY_RETRY.
const LockTimeout = "5s"

// ApplyResult is the outcome of ApplyEventState: the projection's version after the call, and whether the
// state was already there (same or older version: nothing changed).
type ApplyResult struct {
	Version        int64
	AlreadyApplied bool
}

// ApplyEventState stores st in commerce's sale projection when its version is above the row's (one
// transaction, lock_timeout 5 s): the sale_event upsert takes the event row lock (FOR UPDATE, it waits for
// holds), then the shows are upserted ↑ id. Ticket types join in Task 11 (definition columns).
//
// The sale state rule (controller ruling, Task 9 fix round 1): a snapshot may set a commerce-owned column
// (sale_event.sale_stopped / cancelled, sale_show.status CANCELLED) only
//   - when it inserts the row (no command ever touched it: an event stopped or cancelled before the sale
//     state moved to commerce), or
//   - when the column is still a NULL placeholder: a row a command inserted at version 0 with status NULL
//     (a show named by CancelEvent, an event of CancelShow commerce had not seen) takes the snapshot's
//     status, CANCELLED included (and an event's CANCELLED sets cancelled).
//
// It never overwrites a value a command wrote, and CANCELLED is sticky (never cleared). A placeholder's
// sale_stopped is not filled: it may be what StopSale / ResumeSale wrote when they created the row, and the
// two cannot be told apart.
func ApplyEventState(ctx context.Context, pool *pgxpool.Pool, st *eventsv1.EventState) (ApplyResult, error) {
	var res ApplyResult
	err := pgx.BeginFunc(ctx, pool, func(tx pgx.Tx) error {
		if _, err := tx.Exec(ctx, `SELECT set_config('lock_timeout', $1, true)`, LockTimeout); err != nil {
			return err
		}
		err := tx.QueryRow(ctx, `INSERT INTO commerce.sale_event AS se (id, status, sale_stopped, cancelled, title, slug,
            hold_ttl_seconds, max_per_customer_per_show, version)
          VALUES ($1, $2, $3, $2 = 'CANCELLED', $4, $5, $6, $7, $8)
          ON CONFLICT (id) DO UPDATE SET
            status = CASE WHEN se.cancelled THEN 'CANCELLED' WHEN se.status IS NULL THEN EXCLUDED.status
                          WHEN EXCLUDED.status = 'CANCELLED' THEN se.status ELSE EXCLUDED.status END,
            cancelled = se.cancelled OR (se.status IS NULL AND EXCLUDED.status = 'CANCELLED'),
            title = EXCLUDED.title, slug = EXCLUDED.slug, hold_ttl_seconds = EXCLUDED.hold_ttl_seconds,
            max_per_customer_per_show = EXCLUDED.max_per_customer_per_show, version = EXCLUDED.version
          WHERE se.version < EXCLUDED.version
          RETURNING version`, st.GetEventId(), st.GetStatus(), st.GetSaleStoppedAt() != nil, st.GetTitle(), st.GetSlug(),
			st.GetHoldTtlSeconds(), st.GetMaxPerCustomerPerShow(), st.GetVersion()).Scan(&res.Version)
		if errors.Is(err, pgx.ErrNoRows) { // same or older version: the conflict's WHERE kept the row
			res.AlreadyApplied = true
			return tx.QueryRow(ctx, `SELECT version FROM commerce.sale_event WHERE id = $1`, st.GetEventId()).Scan(&res.Version)
		}
		if err != nil {
			return err
		}
		// the snapshot's shows are ordered by id (catalog.BuildEventState): upserted ↑ id, the lock order
		for _, sh := range st.GetShows() {
			var box []byte
			if len(sh.GetSeatmapViewBox()) > 0 {
				if box, err = json.Marshal(sh.GetSeatmapViewBox()); err != nil {
					return err
				}
			}
			var maxPer *int32
			if sh.MaxPerCustomer != nil {
				v := sh.GetMaxPerCustomer()
				maxPer = &v
			}
			if _, err := tx.Exec(ctx, `INSERT INTO commerce.sale_show AS ss (id, event_id, status, starts_at, venue_name, venue_address,
                max_per_customer, seatmap_view_box)
              VALUES ($1, $2, $3, $4, $5, nullif($6, ''), $7, $8)
              ON CONFLICT (id) DO UPDATE SET event_id = EXCLUDED.event_id,
                status = CASE WHEN ss.status = 'CANCELLED' THEN 'CANCELLED' WHEN ss.status IS NULL THEN EXCLUDED.status
                              WHEN EXCLUDED.status = 'CANCELLED' THEN ss.status ELSE EXCLUDED.status END,
                starts_at = EXCLUDED.starts_at, venue_name = EXCLUDED.venue_name, venue_address = EXCLUDED.venue_address,
                max_per_customer = EXCLUDED.max_per_customer, seatmap_view_box = EXCLUDED.seatmap_view_box`,
				sh.GetShowId(), st.GetEventId(), sh.GetStatus(), sh.GetStartsAt().AsTime(), sh.GetVenueName(), sh.GetVenueAddress(),
				maxPer, box); err != nil {
				return err
			}
		}
		return nil
	})
	return res, err
}
