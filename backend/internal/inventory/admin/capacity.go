// Package admin is commerce's inventory behind the catalog backoffice (plan services-split Task 11):
// InventoryAdminService (capacity and buckets, seats, ticket type delete, the admin reads) and ReportService
// (the event list's figures). Commerce owns ticket_type's capacity, buckets and counters, ticket_type_bucket,
// show_seat and show_section; catalog owns the definitions (catalog_ticket_type_def, copied into ticket_type
// by saleproj.ApplyEventState) and the venue seat maps (it sends a show's layout to MaterializeSeats).
//
// Every write is one transaction in the plan's lock order:
//
//	sale_event → sale_show FOR UPDATE → ticket_type (↑ id) → ticket_type_bucket (↑ bucket_no) → show_seat (↑ id)
//
// Holds take sale_event and sale_show FOR SHARE (catalog.SaleSource, the projection), so a write waits for
// the holds in flight and every hold after it sees its result. The first lock wait is bounded by
// LockTimeout (lock_timeout and statement_timeout, as catalogadmin.lockEvent); a timeout is 55P03 / 57014,
// answered UNAVAILABLE ADMIN_BUSY_RETRY (the admin repeats: every write is idempotent).
package admin

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net/http"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"

	commercev1 "github.com/dticket/backend/gen/dticket/commerce/v1"
)

// LockTimeout bounds the wait for the sale rows (buyers hold them FOR SHARE).
const LockTimeout = "5s"

// MaxBuckets is the most inventory buckets a GA ticket type has (ticket_type CHECK).
const MaxBuckets = 64

// Service runs the inventory admin commands and reads on the commerce tables of Pool.
type Service struct {
	Pool *pgxpool.Pool
	Log  *slog.Logger
}

// Error is an answer the backoffice renders as it is: HTTP status, code, message and details (it travels as
// grpcx.ErrorStatus).
type Error struct {
	Status  int
	Code    string
	Msg     string
	Details map[string]any
}

func (e *Error) Error() string { return e.Code + ": " + e.Msg }

func fail(status int, code, msg string, details map[string]any) *Error {
	return &Error{Status: status, Code: code, Msg: msg, Details: details}
}

var (
	errTTNotFound   = fail(http.StatusNotFound, "TICKET_TYPE_NOT_FOUND", "Ticket type not found.", nil)
	errShowNotFound = fail(http.StatusNotFound, "SHOW_NOT_FOUND", "Show not found.", nil)
)

func invalid(issue string) *Error {
	return fail(http.StatusBadRequest, "VALIDATION_FAILED", "Invalid request.", map[string]any{"issues": []string{issue}})
}

func notEditable(status string) *Error {
	return fail(http.StatusConflict, "EVENT_NOT_EDITABLE", "This event can no longer be changed.", map[string]any{"status": status})
}

// tx runs fn in one transaction on the pool.
func (s *Service) tx(ctx context.Context, fn func(pgx.Tx) error) error {
	return pgx.BeginFunc(ctx, s.Pool, fn)
}

// lockSale takes the show's sale rows FOR UPDATE (sale_event, then sale_show) and returns their statuses (a
// cancelled event reads CANCELLED; a placeholder's NULL status reads ""). The lock waits are bounded by
// LockTimeout: lock_timeout for this and every later lock of the transaction, and statement_timeout for the
// event's statement (a write queued behind another admin write waits for its tuple lock first), put back
// right after. A show commerce has no row for is 404 SHOW_NOT_FOUND.
func lockSale(ctx context.Context, tx pgx.Tx, showID string) (eventID, eventStatus, showStatus string, err error) {
	err = tx.QueryRow(ctx, `SELECT event_id::text FROM commerce.sale_show WHERE id = $1`, showID).Scan(&eventID)
	if errors.Is(err, pgx.ErrNoRows) {
		return "", "", "", errShowNotFound
	}
	if err != nil {
		return "", "", "", err
	}
	var prev string
	if err = tx.QueryRow(ctx, `SELECT current_setting('statement_timeout')`).Scan(&prev); err != nil {
		return "", "", "", err
	}
	if _, err = tx.Exec(ctx, `SELECT set_config('lock_timeout', $1, true), set_config('statement_timeout', $1, true)`,
		LockTimeout); err != nil {
		return "", "", "", err
	}
	var cancelled bool
	err = tx.QueryRow(ctx, `SELECT coalesce(status, ''), cancelled FROM commerce.sale_event WHERE id = $1 FOR UPDATE`, eventID).
		Scan(&eventStatus, &cancelled)
	if errors.Is(err, pgx.ErrNoRows) {
		return "", "", "", errShowNotFound
	}
	if err != nil {
		return "", "", "", err
	}
	if _, err = tx.Exec(ctx, `SELECT set_config('statement_timeout', $1, true)`, prev); err != nil {
		return "", "", "", err
	}
	if cancelled {
		eventStatus = "CANCELLED"
	}
	err = tx.QueryRow(ctx, `SELECT coalesce(status, '') FROM commerce.sale_show WHERE id = $1 FOR UPDATE`, showID).Scan(&showStatus)
	return eventID, eventStatus, showStatus, err
}

// editable: an ended or cancelled event's inventory no longer changes.
func editable(eventStatus string) error {
	if eventStatus == "ENDED" || eventStatus == "CANCELLED" {
		return notEditable(eventStatus)
	}
	return nil
}

// lockTicketType locks the ticket type's sale rows, then the ticket type (FOR UPDATE). ok is false when
// commerce has no inventory row for id.
func lockTicketType(ctx context.Context, tx pgx.Tx, id string) (eventStatus string, ok bool, err error) {
	var showID string
	err = tx.QueryRow(ctx, `SELECT show_id::text FROM ticket_type WHERE id = $1`, id).Scan(&showID)
	if errors.Is(err, pgx.ErrNoRows) {
		return "", false, nil
	}
	if err != nil {
		return "", false, err
	}
	if _, eventStatus, _, err = lockSale(ctx, tx, showID); err != nil {
		return "", false, err
	}
	tag, err := tx.Exec(ctx, `SELECT 1 FROM ticket_type WHERE id = $1 FOR UPDATE`, id)
	return eventStatus, err == nil && tag.RowsAffected() == 1, err
}

// SetCapacity is the bucket-aware capacity change of a GA ticket type (spec 07 §5.2, 01 §3.8; moved from
// catalogadmin). capacity and / or buckets (nil = unchanged) are validated against held + sold on the locked
// rows (ticket_type, then every bucket ↑ bucket_no):
//
//   - the bucket count changes only when held + sold = 0 (ticket type and all buckets): the old rows are
//     deleted and n new rows created splitting the capacity (remainder to the lowest bucket_no); none when n = 1.
//   - capacity with n > 1: capacity_i := committed_i + equal share of (newCapacity − Σ committed), remainder to
//     the lowest bucket_no, so capacity_i ≥ committed_i and Σ capacity_i = newCapacity.
//   - capacity with n = 1: newCapacity ≥ held + sold of the ticket type row.
//
// Repeating it is a no-op that succeeds. It returns the ticket type's inventory after the change.
func (s *Service) SetCapacity(ctx context.Context, id string, capacity *int64, buckets *int32) (*commercev1.TicketTypeInventory, error) {
	if !validID(id) {
		return nil, errTTNotFound
	}
	if capacity != nil && (*capacity < 0 || *capacity > 1_000_000) {
		return nil, invalid("capacity: must be 0..1000000")
	}
	if buckets != nil && (*buckets < 1 || *buckets > MaxBuckets) {
		return nil, invalid(fmt.Sprintf("inventoryBuckets: must be 1..%d", MaxBuckets))
	}
	var out *commercev1.TicketTypeInventory
	err := s.tx(ctx, func(tx pgx.Tx) error {
		evStatus, ok, err := lockTicketType(ctx, tx, id)
		if err != nil {
			return err
		}
		if !ok {
			return errTTNotFound
		}
		if err := editable(evStatus); err != nil {
			return err
		}
		if err := applyCapacity(ctx, tx, id, capacity, buckets); err != nil {
			return err
		}
		if capacity != nil || buckets != nil {
			if _, err := tx.Exec(ctx, `UPDATE ticket_type SET capacity = coalesce($2::int, capacity),
                inventory_buckets = coalesce($3::smallint, inventory_buckets), updated_at = now() WHERE id = $1`,
				id, capacity, buckets); err != nil {
				return err
			}
		}
		inv, err := inventoryOf(ctx, tx, `tt.id = $1`, id)
		if err != nil {
			return err
		}
		if len(inv) == 1 {
			out = inv[0]
		}
		return nil
	})
	return out, err
}

// applyCapacity validates and redistributes the buckets (see SetCapacity); the ticket_type columns are
// written by the caller.
func applyCapacity(ctx context.Context, t pgx.Tx, id string, capacity *int64, buckets *int32) error {
	if capacity == nil && buckets == nil {
		return nil
	}
	var n int
	var mode string
	var curCap *int64
	var ttCommitted int64
	if err := t.QueryRow(ctx, `SELECT inventory_buckets, mode::text, capacity, held_count + sold_count
      FROM ticket_type WHERE id = $1`, id).Scan(&n, &mode, &curCap, &ttCommitted); err != nil {
		return err
	}
	if mode == "SEATED" {
		what := "capacity: a SEATED ticket type has no capacity: its seats are assigned on the seat map"
		if capacity == nil {
			what = "inventoryBuckets: a SEATED ticket type has no inventory buckets"
		}
		return invalid(what)
	}
	// every bucket, ↑ bucket_no (07 §5.2)
	rows, err := t.Query(ctx, `SELECT bucket_no, held_count + sold_count FROM ticket_type_bucket
      WHERE ticket_type_id = $1 ORDER BY bucket_no FOR UPDATE`, id)
	if err != nil {
		return err
	}
	committedBy, err := pgx.CollectRows(rows, func(r pgx.CollectableRow) (int64, error) {
		var no int16
		var c int64
		return c, r.Scan(&no, &c)
	})
	if err != nil {
		return err
	}
	committed := ttCommitted
	for _, c := range committedBy {
		committed += c
	}
	newCap := int64(0)
	if capacity != nil {
		newCap = *capacity
	} else if curCap != nil {
		newCap = *curCap
	}
	if capacity != nil && newCap < committed {
		return fail(http.StatusConflict, "CAPACITY_BELOW_COMMITTED", "Capacity cannot go below the tickets held and sold.",
			map[string]any{"committed": committed})
	}

	if buckets != nil && int(*buckets) != n {
		if committed > 0 {
			return fail(http.StatusConflict, "BUCKETS_CHANGE_NEEDS_EMPTY", "Inventory buckets can only change while nothing is held or sold.",
				map[string]any{"committed": committed})
		}
		if _, err := t.Exec(ctx, `DELETE FROM ticket_type_bucket WHERE ticket_type_id = $1`, id); err != nil {
			return err
		}
		if *buckets > 1 {
			return insertBuckets(ctx, t, id, newCap, int(*buckets))
		}
		return nil
	}
	if capacity == nil || n <= 1 {
		return nil
	}
	// n > 1: redistribute the free space over the locked buckets
	if len(committedBy) != n {
		return errors.New("inventory admin: ticket type has inventory_buckets > 1 but a different number of bucket rows")
	}
	free := newCap - committed
	q, rem := free/int64(n), free%int64(n)
	for i, c := range committedBy {
		share := q
		if int64(i) < rem {
			share++
		}
		if _, err := t.Exec(ctx, `UPDATE ticket_type_bucket SET capacity = $3, updated_at = now()
          WHERE ticket_type_id = $1 AND bucket_no = $2 AND capacity <> $3`, id, i, c+share); err != nil {
			return err
		}
	}
	return nil
}

// insertBuckets splits capacity into n rows, the remainder going to the lowest bucket_no (same split as
// inventory.InitBuckets).
func insertBuckets(ctx context.Context, t pgx.Tx, id string, capacity int64, n int) error {
	_, err := t.Exec(ctx, `INSERT INTO ticket_type_bucket (ticket_type_id, bucket_no, capacity)
      SELECT $1, g, $2::int / $3::int + CASE WHEN g < $2::int % $3::int THEN 1 ELSE 0 END
        FROM generate_series(0, $3::int - 1) g`, id, capacity, n)
	return err
}

// DeleteTicketType deletes the inventory row of a ticket type nothing was ever held or sold from, with its
// buckets (locked ↑ bucket_no before the check), only while the event (commerce's locked sale_event) is a
// draft or published, not yet on sale (409 TICKET_TYPE_IN_USE otherwise). Seats or orders that still refer to it: 409
// TICKET_TYPE_IN_USE. Commerce has no row for it: nothing to do (deleted = false), so the admin's repeat after
// a failure on catalog's side succeeds.
func (s *Service) DeleteTicketType(ctx context.Context, id string) (deleted bool, err error) {
	if !validID(id) {
		return false, errTTNotFound
	}
	err = s.tx(ctx, func(tx pgx.Tx) error {
		evStatus, ok, err := lockTicketType(ctx, tx, id)
		if err != nil || !ok {
			return err
		}
		// command-first: commerce checks the precondition under its own lock (catalog's check ran before)
		if evStatus != "DRAFT" && evStatus != "PUBLISHED" {
			return fail(http.StatusConflict, "TICKET_TYPE_IN_USE", "Pause the ticket type instead: the sale has opened.",
				map[string]any{"eventStatus": evStatus})
		}
		var inUse bool
		if err := tx.QueryRow(ctx, `SELECT EXISTS (SELECT 1 FROM ticket_type WHERE id = $1 AND held_count + sold_count > 0)
            OR EXISTS (SELECT 1 FROM (SELECT held_count, sold_count FROM ticket_type_bucket WHERE ticket_type_id = $1
                 ORDER BY bucket_no FOR UPDATE) b WHERE held_count + sold_count > 0)`, id).Scan(&inUse); err != nil {
			return err
		}
		if inUse {
			return fail(http.StatusConflict, "TICKET_TYPE_IN_USE", "Tickets of this type are held or sold.", nil)
		}
		if _, err := tx.Exec(ctx, `DELETE FROM ticket_type_bucket WHERE ticket_type_id = $1`, id); err != nil {
			return err
		}
		tag, err := tx.Exec(ctx, `DELETE FROM ticket_type WHERE id = $1 AND held_count = 0 AND sold_count = 0`, id)
		if isFK(err) { // seats of the show are assigned to it (show_seat), or orders refer to it
			return fail(http.StatusConflict, "TICKET_TYPE_IN_USE", "Seats or orders refer to this ticket type.", nil)
		}
		if err != nil {
			return err
		}
		if tag.RowsAffected() == 0 {
			return fail(http.StatusConflict, "TICKET_TYPE_IN_USE", "Tickets of this type are held or sold.", nil)
		}
		deleted = true
		return nil
	})
	return deleted, err
}

func isFK(err error) bool {
	var pe interface{ SQLState() string }
	return errors.As(err, &pe) && pe.SQLState() == "23503"
}
