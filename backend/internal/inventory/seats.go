package inventory

import (
	"context"
	"errors"
	"sort"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
)

// Seats (01 §3.4 step 4a/4b). Every statement that takes show_seat rows on the buying path uses
// FOR UPDATE SKIP LOCKED: a seat another transaction holds a lock on counts as taken, so a buyer never waits on
// show_seat — overlapping seat sets cannot deadlock, and a lost race fails fast with SEAT_UNAVAILABLE.

// seatInfo is the non-locking read of a requested seat, before SQL.
type seatInfo struct {
	ID, ShowID, Status string
	TicketTypeID       *string
}

// heldSeat is one seat the hold now owns.
type heldSeat struct {
	ID, TicketTypeID, Row, Number, SectionID string
	RowOrder, Pos                            int
}

func (s heldSeat) label() string { return s.Row + "-" + s.Number }

// dedupeSeats canonicalises, dedupes (the same seat twice counts once, 01 §3.4 step 4a) and sorts the
// requested ids (↑ id, the show_seat lock order). A malformed id is INVALID_SEAT_SELECTION.
func dedupeSeats(ids []string) ([]string, error) {
	seen := map[string]bool{}
	out := make([]string, 0, len(ids))
	for _, id := range ids {
		u, err := uuid.Parse(id)
		if err != nil {
			return nil, invalidSeatSelection("SEAT_NOT_IN_SHOW")
		}
		if s := u.String(); !seen[s] {
			seen[s] = true
			out = append(out, s)
		}
	}
	sort.Strings(out)
	return out, nil
}

// readSeats reads the requested seats without locking. A seat of another show (or unknown) →
// INVALID_SEAT_SELECTION; seats not available right now → SEAT_UNAVAILABLE (fail before touching quota).
func readSeats(ctx context.Context, tx pgx.Tx, showID string, ids []string) (map[string]seatInfo, error) {
	rows, err := tx.Query(ctx, `SELECT id::text, show_id::text, status::text, ticket_type_id::text
      FROM show_seat WHERE id = ANY($1::uuid[])`, ids)
	if err != nil {
		return nil, err
	}
	list, err := pgx.CollectRows(rows, func(r pgx.CollectableRow) (seatInfo, error) {
		var s seatInfo
		return s, r.Scan(&s.ID, &s.ShowID, &s.Status, &s.TicketTypeID)
	})
	if err != nil {
		return nil, err
	}
	m := make(map[string]seatInfo, len(list))
	for _, s := range list {
		m[s.ID] = s
	}
	var taken []string
	for _, id := range ids {
		s, ok := m[id]
		if !ok || s.ShowID != showID {
			return nil, invalidSeatSelection("SEAT_NOT_IN_SHOW")
		}
		if s.Status != "available" || s.TicketTypeID == nil {
			taken = append(taken, id)
		}
	}
	if len(taken) > 0 {
		return nil, seatUnavailable(taken)
	}
	return m, nil
}

// takeSeatsSQL is 01 §3.4 step 4a.
const takeSeatsSQL = `WITH locked AS (
    SELECT id FROM show_seat
     WHERE show_id = $1 AND id = ANY($2::uuid[]) AND status = 'available'
     ORDER BY id
     FOR UPDATE SKIP LOCKED
  )
  UPDATE show_seat s
     SET status = 'held', hold_id = $3, version = s.version + 1, updated_at = now()
    FROM locked
   WHERE s.id = locked.id AND s.status = 'available'
  RETURNING s.id::text, s.ticket_type_id::text, s.row_label, s.seat_number, s.section_id::text, s.row_order, s.pos_in_row`

// takeSeats runs step 4a for ids (sorted) and returns the seats taken plus the requested ids it could not
// take: not available, locked by another transaction, or no longer of ticket type want[id] (an admin
// re-assigned it after our read). When missing is not empty the seats that were taken stay held by this
// statement: the caller must roll back (to its savepoint).
func takeSeats(ctx context.Context, tx pgx.Tx, showID, holdID string, ids []string, want func(id string) string) (
	got []heldSeat, missing []string, err error) {
	rows, err := tx.Query(ctx, takeSeatsSQL, showID, ids, holdID)
	if err != nil {
		return nil, nil, err
	}
	got, err = pgx.CollectRows(rows, func(r pgx.CollectableRow) (heldSeat, error) {
		var s heldSeat
		return s, r.Scan(&s.ID, &s.TicketTypeID, &s.Row, &s.Number, &s.SectionID, &s.RowOrder, &s.Pos)
	})
	if err != nil {
		return nil, nil, err
	}
	ok := make(map[string]bool, len(got))
	for _, s := range got {
		if s.TicketTypeID == want(s.ID) {
			ok[s.ID] = true
		}
	}
	for _, id := range ids {
		if !ok[id] {
			missing = append(missing, id)
		}
	}
	return got, missing, nil
}

// savepoint runs fn inside SAVEPOINT name: fn's (false, nil) or error rolls back to it, (true, nil)
// releases it. The tx stays usable after a rollback.
func savepoint(ctx context.Context, tx pgx.Tx, name string, fn func() (bool, error)) (bool, error) {
	if _, err := tx.Exec(ctx, `SAVEPOINT `+name); err != nil {
		return false, err
	}
	ok, err := fn()
	if err != nil || !ok {
		if _, rbErr := tx.Exec(ctx, `ROLLBACK TO SAVEPOINT `+name); rbErr != nil {
			return false, errors.Join(err, rbErr)
		}
		return false, err
	}
	_, err = tx.Exec(ctx, `RELEASE SAVEPOINT `+name)
	return err == nil, err
}

// sortSeats orders held seats for the hold's items: ticket type, section, row, position.
func sortSeats(s []heldSeat) {
	sort.Slice(s, func(i, j int) bool {
		a, b := s[i], s[j]
		if a.TicketTypeID != b.TicketTypeID {
			return a.TicketTypeID < b.TicketTypeID
		}
		if a.SectionID != b.SectionID {
			return a.SectionID < b.SectionID
		}
		if a.RowOrder != b.RowOrder {
			return a.RowOrder < b.RowOrder
		}
		return a.Pos < b.Pos
	})
}
