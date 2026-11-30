package admin

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"regexp"
	"strings"

	"github.com/jackc/pgx/v5"

	commercev1 "github.com/dticket/backend/gen/dticket/commerce/v1"
)

// A show's seats (spec 01 §2.3–§2.4, moved from catalogadmin): catalog materializes a draft show from its venue
// seat map (it sends the layout: seats with their order and rank, the sections, the view box), then staff
// price seats with a SEATED ticket type or block them. Both lock the show's sale rows FOR UPDATE first, so
// they wait for the holds in flight (holds take seats with FOR UPDATE SKIP LOCKED after the same rows FOR
// SHARE); assign then locks the show_seat rows ↑ id.

var uuidRe = regexp.MustCompile(`(?i)^[0-9a-f]{8}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{12}$`)

func validID(id string) bool { return uuidRe.MatchString(id) }

// MaxSeats bounds a layout or a seat list (catalogadmin's stringList bound).
const MaxSeats = 50_000

// Materialize replaces the show's show_seat rows and show_section snapshot with the layout (every seat
// blocked/UNASSIGNED until a ticket type is assigned) and sets the show's view box in commerce's sale row.
// Only while the event is a draft (409 EVENT_NOT_DRAFT), the show is scheduled (409 SHOW_NOT_EDITABLE) and
// nothing is held or sold (409 SEATS_IN_USE); a zone a ticket type sells must be one of the layout's zone
// sections (409 ZONE_IN_USE). Repeating it with the same layout gives the same seats (new ids).
func (s *Service) Materialize(ctx context.Context, req *commercev1.MaterializeSeatsRequest) (int64, error) {
	showID := strings.ToLower(req.GetShowId())
	if !validID(showID) {
		return 0, errShowNotFound
	}
	if len(req.GetSeats()) > MaxSeats {
		return 0, invalid("seats: at most 50000")
	}
	if vb := req.GetViewBox(); len(vb) != 0 && len(vb) != 4 {
		return 0, invalid("viewBox: x, y, width, height")
	}
	zones := []string{}
	for _, sec := range req.GetSections() {
		if !validID(sec.GetSectionId()) {
			return 0, invalid("sections: section_id must be a uuid")
		}
		if sec.GetZone() {
			zones = append(zones, sec.GetCode())
		}
	}
	n := len(req.GetSeats())
	seatIDs, sectionIDs := make([]string, n), make([]string, n)
	labels, numbers := make([]string, n), make([]string, n)
	idx, rowOrder, pos, rank := make([]int32, n), make([]int32, n), make([]int32, n), make([]int32, n)
	xs, ys := make([]*float64, n), make([]*float64, n)
	for i, st := range req.GetSeats() {
		if !validID(st.GetSeatId()) || !validID(st.GetSectionId()) {
			return 0, invalid("seats: seat_id and section_id must be uuids")
		}
		seatIDs[i], sectionIDs[i], labels[i], numbers[i] = st.GetSeatId(), st.GetSectionId(), st.GetRowLabel(), st.GetSeatNumber()
		idx[i], rowOrder[i], pos[i], rank[i] = st.GetIdx(), st.GetRowOrder(), st.GetPosInRow(), st.GetRank()
		xs[i], ys[i] = st.X, st.Y
	}
	var count int64
	err := s.tx(ctx, func(tx pgx.Tx) error {
		_, evStatus, status, err := lockSale(ctx, tx, showID)
		if err != nil {
			return err
		}
		if evStatus != "DRAFT" {
			return fail(http.StatusConflict, "EVENT_NOT_DRAFT", "Seats can only be (re)created while the event is a draft.",
				map[string]any{"status": evStatus})
		}
		if status != "SCHEDULED" {
			return fail(http.StatusConflict, "SHOW_NOT_EDITABLE", "Only a scheduled show gets seats.", map[string]any{"status": status})
		}
		if err := seatsInUse(ctx, tx, showID); err != nil {
			return err
		}
		var lost []string
		if err := tx.QueryRow(ctx, `SELECT coalesce(array_agg(zone_code ORDER BY zone_code), '{}') FROM ticket_type
            WHERE show_id = $1 AND zone_code IS NOT NULL AND NOT (zone_code = ANY($2::text[]))`, showID, zones).Scan(&lost); err != nil {
			return err
		}
		if len(lost) > 0 {
			return fail(http.StatusConflict, "ZONE_IN_USE", "Ticket types sell zones the venue's map no longer has.", map[string]any{"zones": lost})
		}
		if _, err := tx.Exec(ctx, `DELETE FROM show_seat WHERE show_id = $1`, showID); err != nil {
			if isFK(err) { // refunded order items still point at the old seats
				return fail(http.StatusConflict, "SEATS_IN_USE", "Orders refer to this show's seats.", nil)
			}
			return err
		}
		tag, err := tx.Exec(ctx, `INSERT INTO show_seat (id, show_id, seat_id, idx, section_id, row_label, seat_number,
              row_order, pos_in_row, rank, status, block_reason, x, y)
            SELECT gen_random_uuid(), $1, u.seat_id, u.idx, u.section_id, u.row_label, u.seat_number, u.row_order, u.pos_in_row,
                   u.rank, 'blocked', 'UNASSIGNED', u.x::numeric, u.y::numeric
              FROM unnest($2::uuid[], $3::int[], $4::uuid[], $5::text[], $6::text[], $7::int[], $8::int[], $9::int[],
                          $10::float8[], $11::float8[])
                AS u(seat_id, idx, section_id, row_label, seat_number, row_order, pos_in_row, rank, x, y)`,
			showID, seatIDs, idx, sectionIDs, labels, numbers, rowOrder, pos, rank, xs, ys)
		if err != nil {
			return err
		}
		count = tag.RowsAffected()
		if _, err := tx.Exec(ctx, `DELETE FROM show_section WHERE show_id = $1`, showID); err != nil {
			return err
		}
		for _, sec := range req.GetSections() {
			if _, err := tx.Exec(ctx, `INSERT INTO show_section (show_id, section_id, code, name, geometry, color, sort_order, is_zone)
                VALUES ($1, $2, nullif($3, ''), $4, $5, $6, $7, $8)`, showID, sec.GetSectionId(), sec.GetCode(), sec.GetName(),
				sec.Geometry, sec.Color, sec.GetSortOrder(), sec.GetZone()); err != nil {
				return err
			}
		}
		var box []byte
		if len(req.GetViewBox()) == 4 {
			if box, err = json.Marshal(req.GetViewBox()); err != nil {
				return err
			}
		}
		_, err = tx.Exec(ctx, `UPDATE commerce.sale_show SET seatmap_view_box = $2 WHERE id = $1`, showID, box)
		return err
	})
	return count, err
}

func seatsInUse(ctx context.Context, tx pgx.Tx, showID string) error {
	var n int
	if err := tx.QueryRow(ctx, `SELECT count(*) FROM show_seat WHERE show_id = $1 AND status IN ('held', 'sold')`, showID).Scan(&n); err != nil {
		return err
	}
	if n > 0 {
		return fail(http.StatusConflict, "SEATS_IN_USE", "Seats of this show are held or sold.", map[string]any{"seats": n})
	}
	return nil
}

// Assign prices or blocks seats of the show (01 §2.4):
//
//	ticketTypeID set: the seats of sectionCodes (of the show's snapshot) and seatIDs that are blocked/UNASSIGNED
//	or available get the (SEATED, same show, active or paused) ticket type and become available.
//	block: the available seats of seatIDs become blocked/ADMIN.
//
// Held / sold seats are never touched (skipped). It returns how many seats changed and how many it named.
func (s *Service) Assign(ctx context.Context, req *commercev1.AssignSeatsRequest) (updated, matched int64, err error) {
	showID := strings.ToLower(req.GetShowId())
	if !validID(showID) {
		return 0, 0, errShowNotFound
	}
	seatIDs := make([]string, 0, len(req.GetSeatIds()))
	for _, id := range req.GetSeatIds() {
		if !validID(id) {
			return 0, 0, invalid("showSeatIds: invalid item")
		}
		seatIDs = append(seatIDs, strings.ToLower(id))
	}
	if len(seatIDs) > MaxSeats || len(req.GetSectionCodes()) > MaxSeats {
		return 0, 0, invalid("showSeatIds: must be an array")
	}
	codes := append([]string{}, req.GetSectionCodes()...)
	block := req.GetBlock()
	if block && (req.TicketTypeId != nil || len(codes) > 0) {
		return 0, 0, invalid("block: takes showSeatIds only")
	}
	if !block && req.TicketTypeId == nil {
		return 0, 0, invalid("ticketTypeId: required")
	}
	err = s.tx(ctx, func(tx pgx.Tx) error {
		_, evStatus, status, err := lockSale(ctx, tx, showID)
		if err != nil {
			return err
		}
		if err := editable(evStatus); err != nil {
			return err
		}
		if status != "SCHEDULED" {
			return fail(http.StatusConflict, "SHOW_NOT_EDITABLE", "Seats of a cancelled or ended show cannot change.", map[string]any{"status": status})
		}
		if block {
			if err := tx.QueryRow(ctx, `SELECT count(*) FROM show_seat WHERE show_id = $1 AND id = ANY($2::uuid[])`, showID, seatIDs).
				Scan(&matched); err != nil {
				return err
			}
			tag, err := tx.Exec(ctx, `WITH s AS (SELECT id FROM show_seat WHERE show_id = $1 AND id = ANY($2::uuid[]) AND status = 'available'
                 ORDER BY id FOR UPDATE)
               UPDATE show_seat t SET status = 'blocked', block_reason = 'ADMIN', version = t.version + 1, updated_at = now()
                 FROM s WHERE t.id = s.id AND t.status = 'available'`, showID, seatIDs)
			if err != nil {
				return err
			}
			updated = tag.RowsAffected()
			return nil
		}
		ttID := strings.ToLower(req.GetTicketTypeId())
		if !validID(ttID) {
			return errTTNotFound
		}
		var ttShow, mode, ttStatus string
		err = tx.QueryRow(ctx, `SELECT show_id::text, mode::text, status FROM ticket_type WHERE id = $1`, ttID).Scan(&ttShow, &mode, &ttStatus)
		if errors.Is(err, pgx.ErrNoRows) || err == nil && ttShow != showID {
			return errTTNotFound
		}
		if err != nil {
			return err
		}
		if mode != "SEATED" {
			return fail(http.StatusUnprocessableEntity, "TICKET_TYPE_NOT_SEATED", "Seats take a SEATED ticket type.", map[string]any{"mode": mode})
		}
		if ttStatus != "ACTIVE" && ttStatus != "PAUSED" {
			return fail(http.StatusConflict, "TICKET_TYPE_NOT_ACTIVE", "Seats take an active or paused ticket type.", map[string]any{"status": ttStatus})
		}
		// a section code is resolved in the show's own snapshot (show_section), not the venue's live map
		const sel = `FROM show_seat ss LEFT JOIN show_section sc ON sc.show_id = ss.show_id AND sc.section_id = ss.section_id
              WHERE ss.show_id = $1 AND (sc.code = ANY($2::text[]) OR ss.id = ANY($3::uuid[]))`
		if err := tx.QueryRow(ctx, `SELECT count(*) `+sel, showID, codes, seatIDs).Scan(&matched); err != nil {
			return err
		}
		tag, err := tx.Exec(ctx, `WITH s AS (SELECT ss.id `+sel+`
                 AND (ss.status = 'available' OR (ss.status = 'blocked' AND ss.block_reason = 'UNASSIGNED'))
                 ORDER BY ss.id FOR UPDATE OF ss)
               UPDATE show_seat t SET ticket_type_id = $4, status = 'available', block_reason = NULL,
                      version = t.version + 1, updated_at = now()
                 FROM s WHERE t.id = s.id`, showID, codes, seatIDs, ttID)
		if err != nil {
			return err
		}
		updated = tag.RowsAffected()
		return nil
	})
	return updated, matched, err
}

// CountCommittedSeatsByVenue counts the held and sold seats of the shows at the venue (commerce knows a show's
// venue from catalog's snapshot: sale_show.venue_id).
func (s *Service) CountCommittedSeatsByVenue(ctx context.Context, venueID string) (held, sold int64, err error) {
	if !validID(venueID) {
		return 0, 0, fail(http.StatusNotFound, "VENUE_NOT_FOUND", "Venue not found.", nil)
	}
	err = s.Pool.QueryRow(ctx, `SELECT count(*) FILTER (WHERE ss.status = 'held'), count(*) FILTER (WHERE ss.status = 'sold')
      FROM show_seat ss JOIN commerce.sale_show s ON s.id = ss.show_id
     WHERE s.venue_id = $1 AND ss.status IN ('held', 'sold')`, venueID).Scan(&held, &sold)
	return held, sold, err
}
