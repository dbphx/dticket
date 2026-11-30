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
	"sort"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"

	eventsv1 "github.com/dticket/backend/gen/dticket/events/v1"
)

// LockTimeout bounds every lock wait of a sale state write (buyers' holds keep the rows FOR SHARE), and every
// statement of its transaction: lock_timeout is per lock wait, so a write queued behind another writer of the
// row would wait for that one's tuple lock first and then again for the buyers (2 × 5 s); statement_timeout
// keeps the whole wait at 5 s. A timeout is 55P03 / 57014: catalog's admin route answers 503 ADMIN_BUSY_RETRY
// (a push: details.propagation "pending").
const LockTimeout = "5s"

// ApplyResult is the outcome of ApplyEventState: the projection's version after the call, and whether the
// state was already there (same or older version: nothing changed).
type ApplyResult struct {
	Version        int64
	AlreadyApplied bool
}

// ApplyEventState stores st in commerce's sale projection when its version is above the row's (one
// transaction, lock_timeout 5 s): the sale_event upsert takes the event row lock (FOR UPDATE, it waits for
// holds), then the shows are upserted ↑ id, then the ticket types ↑ id (applyTicketTypes: definition columns, and
// the inventory row of a ticket type commerce has not seen).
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
		if _, err := tx.Exec(ctx, `SELECT set_config('lock_timeout', $1, true), set_config('statement_timeout', $1, true)`, LockTimeout); err != nil {
			return err
		}
		err := tx.QueryRow(ctx, `INSERT INTO sale_event AS se (id, status, sale_stopped, cancelled, title, slug,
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
			return tx.QueryRow(ctx, `SELECT version FROM sale_event WHERE id = $1`, st.GetEventId()).Scan(&res.Version)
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
			if _, err := tx.Exec(ctx, `INSERT INTO sale_show AS ss (id, event_id, status, starts_at, venue_name, venue_address,
                max_per_customer, seatmap_view_box, venue_id, name)
              VALUES ($1, $2, $3, $4, $5, nullif($6, ''), $7, $8, nullif($9, '')::uuid, nullif($10, ''))
              ON CONFLICT (id) DO UPDATE SET event_id = EXCLUDED.event_id,
                status = CASE WHEN ss.status = 'CANCELLED' THEN 'CANCELLED' WHEN ss.status IS NULL THEN EXCLUDED.status
                              WHEN EXCLUDED.status = 'CANCELLED' THEN ss.status ELSE EXCLUDED.status END,
                starts_at = EXCLUDED.starts_at, venue_name = EXCLUDED.venue_name, venue_address = EXCLUDED.venue_address,
                max_per_customer = EXCLUDED.max_per_customer, seatmap_view_box = EXCLUDED.seatmap_view_box,
                venue_id = coalesce(EXCLUDED.venue_id, ss.venue_id), name = EXCLUDED.name`,
				sh.GetShowId(), st.GetEventId(), sh.GetStatus(), sh.GetStartsAt().AsTime(), sh.GetVenueName(), sh.GetVenueAddress(),
				maxPer, box, sh.GetVenueId(), sh.GetName()); err != nil {
				return err
			}
		}
		return applyTicketTypes(ctx, tx, st)
	})
	return res, err
}

// badTicketTypes reports a ticket type of st that ApplyEventState cannot store: an id that is not a uuid, an
// unknown mode, a missing sale window, or a GA type without its initial capacity.
func badTicketTypes(st *eventsv1.EventState) bool {
	for _, sh := range st.GetShows() {
		for _, tt := range sh.GetTicketTypes() {
			if validIDs(tt.GetTicketTypeId()) != nil || (tt.GetMode() != "GA" && tt.GetMode() != "SEATED") ||
				tt.GetSaleStartsAt() == nil || tt.GetSaleEndsAt() == nil || (tt.GetMode() == "GA" && tt.InitialCapacity == nil) {
				return true
			}
		}
	}
	return false
}

// hideAbsent sets HIDDEN on the inventory rows of the snapshot's shows that the snapshot no longer carries
// (catalog deleted the definition, or a snapshot built between commerce's DeleteTicketType and catalog's
// delete recreated the row) and that nothing was ever held or sold from: such an orphan must not be held by
// its id. A row with tickets is left as it is (catalog never deletes the definition of one). ↑ id.
func hideAbsent(ctx context.Context, tx pgx.Tx, st *eventsv1.EventState, all []showTicketType) error {
	shows := make([]string, 0, len(st.GetShows()))
	for _, sh := range st.GetShows() {
		shows = append(shows, sh.GetShowId())
	}
	keep := make([]string, 0, len(all))
	for _, x := range all {
		keep = append(keep, x.tt.GetTicketTypeId())
	}
	if len(shows) == 0 {
		return nil
	}
	rows, err := tx.Query(ctx, `SELECT id::text FROM ticket_type WHERE show_id = ANY($1::uuid[]) AND NOT (id = ANY($2::uuid[]))
        AND status <> 'HIDDEN' ORDER BY id`, shows, keep)
	if err != nil {
		return err
	}
	ids, err := pgx.CollectRows(rows, pgx.RowTo[string])
	if err != nil {
		return err
	}
	for _, id := range ids {
		if _, err := tx.Exec(ctx, `UPDATE ticket_type t SET status = 'HIDDEN', updated_at = now()
            WHERE t.id = $1 AND t.held_count = 0 AND t.sold_count = 0
              AND NOT EXISTS (SELECT 1 FROM ticket_type_bucket b WHERE b.ticket_type_id = t.id AND b.held_count + b.sold_count > 0)`,
			id); err != nil {
			return err
		}
	}
	return nil
}

type showTicketType struct {
	showID string
	tt     *eventsv1.TicketTypeState
}

// applyTicketTypes copies the snapshot's ticket type definitions into commerce's inventory rows (ticket_type),
// ↑ id (the lock order; the caller holds sale_event and the shows FOR UPDATE). A ticket type commerce has not
// seen gets its inventory row: capacity initial_capacity, inventory_buckets (and its bucket rows, the capacity
// split evenly, the remainder to the lowest bucket_no). For a known one only the definition columns change:
// the capacity, the buckets and the counters are commerce's (InventoryAdminService). A ticket type missing
// from the snapshot with nothing held or sold becomes HIDDEN (hideAbsent): catalog deletes a definition only
// after DeleteTicketType removed the row, so such a row is an orphan.
//
// A zone moves between two ticket types of a show in one snapshot (ticket_type_show_zone_uq): every zone that
// changes is cleared first, then the rows are written.
func applyTicketTypes(ctx context.Context, tx pgx.Tx, st *eventsv1.EventState) error {
	var all []showTicketType
	for _, sh := range st.GetShows() {
		for _, tt := range sh.GetTicketTypes() {
			all = append(all, showTicketType{sh.GetShowId(), tt})
		}
	}
	sort.Slice(all, func(i, j int) bool { return all[i].tt.GetTicketTypeId() < all[j].tt.GetTicketTypeId() })
	if err := hideAbsent(ctx, tx, st, all); err != nil {
		return err
	}
	for _, x := range all {
		if _, err := tx.Exec(ctx, `UPDATE ticket_type SET zone_code = NULL, updated_at = now()
            WHERE id = $1 AND zone_code IS NOT NULL AND zone_code IS DISTINCT FROM $2`, x.tt.GetTicketTypeId(), x.tt.ZoneCode); err != nil {
			return err
		}
	}
	for _, x := range all {
		tt := x.tt
		buckets := max(tt.GetInventoryBuckets(), 1)
		var capacity *int64
		if tt.GetMode() == "GA" {
			c := tt.GetInitialCapacity()
			capacity = &c
		}
		var inserted bool
		if err := tx.QueryRow(ctx, `INSERT INTO ticket_type AS t (id, show_id, seq_no, code, name, description, price, mode, capacity,
              inventory_buckets, min_per_order, max_per_order, sale_starts_at, sale_ends_at, status, sort_order, zone_code)
            VALUES ($1, $2, $3, $4, $5, $6, $7, $8::inventory_mode, $9, $10, $11, $12, $13, $14, $15, $16, $17)
            ON CONFLICT (id) DO UPDATE SET seq_no = EXCLUDED.seq_no, code = EXCLUDED.code, name = EXCLUDED.name,
              description = EXCLUDED.description, price = EXCLUDED.price, min_per_order = EXCLUDED.min_per_order,
              max_per_order = EXCLUDED.max_per_order, sale_starts_at = EXCLUDED.sale_starts_at, sale_ends_at = EXCLUDED.sale_ends_at,
              status = EXCLUDED.status, sort_order = EXCLUDED.sort_order, zone_code = EXCLUDED.zone_code, updated_at = now()
            RETURNING (xmax = 0)`, tt.GetTicketTypeId(), x.showID, tt.GetSeqNo(), tt.GetCode(), tt.GetName(), tt.GetDescription(),
			tt.GetPrice(), tt.GetMode(), capacity, buckets, tt.GetMinPerOrder(), tt.GetMaxPerOrder(), tt.GetSaleStartsAt().AsTime(),
			tt.GetSaleEndsAt().AsTime(), tt.GetStatus(), tt.GetSortOrder(), tt.ZoneCode).Scan(&inserted); err != nil {
			return err
		}
		if inserted && buckets > 1 && capacity != nil {
			if _, err := tx.Exec(ctx, `INSERT INTO ticket_type_bucket (ticket_type_id, bucket_no, capacity)
                SELECT $1, g, $2::int / $3::int + CASE WHEN g < $2::int % $3::int THEN 1 ELSE 0 END
                  FROM generate_series(0, $3::int - 1) g`, tt.GetTicketTypeId(), *capacity, buckets); err != nil {
				return err
			}
		}
	}
	return nil
}
