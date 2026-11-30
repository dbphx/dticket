package catalogadmin

import (
	"context"
	"errors"
	"io"
	"mime"
	"net/http"
	"sort"
	"strings"

	"github.com/jackc/pgx/v5"
)

// Seat maps (spec 01 §2): staff upload a seatmap/v1 JSON file per venue (no visual editor), materialize it
// into a show's show_seat snapshot (01 §2.3), then price seats by assigning a SEATED ticket type (01 §2.4).
//
// Locks: the seat map PUT locks the venue row FOR UPDATE; materialize / assign lock event → show FOR UPDATE
// (lockShow, so they wait for holds in flight, which hold both FOR SHARE) and materialize then takes the venue
// FOR SHARE; assign locks the show_seat rows ↑ id.

var errVenueNotFound = fail(404, "VENUE_NOT_FOUND", "Venue not found.", nil)

// putSeatMap replaces a venue's seat map: PUT /v1/admin/venues/{id}/seatmap[?dryRun=true], body = the file.
func (m *Module) putSeatMap(ctx context.Context, r *http.Request, staff string, _ *in) (int, any, error) {
	venueID, err := pathID(r, errVenueNotFound)
	if err != nil {
		return 0, nil, err
	}
	if mt, _, err := mime.ParseMediaType(r.Header.Get("Content-Type")); err != nil || mt != "application/json" {
		return 0, nil, fail(415, "UNSUPPORTED_MEDIA_TYPE", "Upload the seat map as application/json.", nil)
	}
	raw, err := io.ReadAll(io.LimitReader(r.Body, SeatMapMaxBytes+1))
	if err != nil {
		return 0, nil, fail(400, "VALIDATION_FAILED", "Unreadable body.", nil)
	}
	if len(raw) > SeatMapMaxBytes {
		return 0, nil, fail(413, "PAYLOAD_TOO_LARGE", "The seat map file is larger than 2 MB.", map[string]any{"maxBytes": SeatMapMaxBytes})
	}
	sm, issues := ParseSeatMap(raw)
	if len(issues) > 0 {
		return 0, nil, fail(422, "SEATMAP_INVALID", "The seat map file is not valid.", map[string]any{"issues": issues})
	}
	dryRun := r.URL.Query().Get("dryRun") == "true"
	out := map[string]any{"sections": len(sm.Sections), "seats": sm.SeatCount(), "zones": sm.ZoneCount()}
	err = m.repo.tx(ctx, func(t pgx.Tx) error {
		var version int
		err := t.QueryRow(ctx, `SELECT seatmap_version FROM venue WHERE id = $1 FOR UPDATE`, venueID).Scan(&version)
		if errors.Is(err, pgx.ErrNoRows) {
			return errVenueNotFound
		}
		if err != nil {
			return err
		}
		var inUse int
		if err := t.QueryRow(ctx, `SELECT count(*) FROM show_seat ss JOIN show s ON s.id = ss.show_id
           WHERE s.venue_id = $1 AND ss.status IN ('held', 'sold')`, venueID).Scan(&inUse); err != nil {
			return err
		}
		if inUse > 0 {
			return fail(409, "SEATMAP_IN_USE", "Seats of a show at this venue are held or sold.", map[string]any{"seats": inUse})
		}
		if dryRun {
			out["version"], out["dryRun"] = version, true
			return nil
		}
		if version, err = replaceSeatMap(ctx, t, venueID, sm); err != nil {
			return err
		}
		out["version"] = version
		return audit(ctx, t, staff, "CATALOG_SEATMAP_IMPORT", venueID, map[string]any{"version": version,
			"sections": len(sm.Sections), "seats": sm.SeatCount(), "zones": sm.ZoneCount()})
	})
	return 200, out, err
}

// replaceSeatMap: seats no show_seat refers to are deleted, the others soft-deleted (shows keep their
// snapshot until re-materialized); sections left without seats and not referenced by a show_seat are deleted;
// a section whose code is still there is reused (updated), others inserted; then the new seats.
func replaceSeatMap(ctx context.Context, t pgx.Tx, venueID string, sm SeatMap) (int, error) {
	for _, q := range []string{
		`DELETE FROM seat s WHERE s.venue_id = $1 AND NOT EXISTS (SELECT 1 FROM show_seat ss WHERE ss.seat_id = s.id)`,
		`UPDATE seat SET is_deleted = true WHERE venue_id = $1 AND NOT is_deleted`,
		`DELETE FROM venue_section vs WHERE vs.venue_id = $1
           AND NOT EXISTS (SELECT 1 FROM seat WHERE section_id = vs.id)
           AND NOT EXISTS (SELECT 1 FROM show_seat WHERE section_id = vs.id)`,
	} {
		if _, err := t.Exec(ctx, q, venueID); err != nil {
			return 0, err
		}
	}
	var rows [][]any
	for _, sec := range sm.Sections {
		var secID string
		if err := t.QueryRow(ctx, `INSERT INTO venue_section (venue_id, code, name, priority, sort_order, geometry, color, is_zone)
           VALUES ($1, $2, $3, $4, $5, $6, $7, $8)
           ON CONFLICT (venue_id, code) DO UPDATE SET name = EXCLUDED.name, priority = EXCLUDED.priority,
             sort_order = EXCLUDED.sort_order, geometry = EXCLUDED.geometry, color = EXCLUDED.color, is_zone = EXCLUDED.is_zone
           RETURNING id::text`, venueID, sec.Code, sec.Name, sec.Priority, sec.SortOrder, sec.Geometry, sec.Color, sec.Zone).Scan(&secID); err != nil {
			return 0, err
		}
		for ri, row := range sec.Rows {
			for i, s := range row.Seats {
				attrs := []byte(`{}`)
				if s.Obstructed {
					attrs = []byte(`{"obstructed":true}`)
				}
				rows = append(rows, []any{venueID, secID, row.Label, s.Number, ri, row.PosOf(i), string(attrs), s.X, s.Y})
			}
		}
	}
	if _, err := t.CopyFrom(ctx, pgx.Identifier{"seat"},
		[]string{"venue_id", "section_id", "row_label", "seat_number", "row_order", "pos_in_row", "attributes", "x", "y"},
		pgx.CopyFromRows(rows)); err != nil {
		return 0, err
	}
	var version int
	err := t.QueryRow(ctx, `UPDATE venue SET seatmap_view_box = $2, seatmap_version = seatmap_version + 1, updated_at = now()
       WHERE id = $1 RETURNING seatmap_version`, venueID, sm.ViewBox).Scan(&version)
	return version, err
}

// getSeatMap exports the venue's live seat map in the seatmap/v1 format (it uploads back unchanged).
func (m *Module) getSeatMap(ctx context.Context, r *http.Request, _ string, _ *in) (int, any, error) {
	venueID, err := pathID(r, errVenueNotFound)
	if err != nil {
		return 0, nil, err
	}
	sm, err := exportSeatMap(ctx, m.repo.pool, venueID)
	return 200, sm, err
}

func exportSeatMap(ctx context.Context, db pgxQ, venueID string) (SeatMap, error) {
	sm := SeatMap{Format: SeatMapFormat, Sections: []SeatMapSection{}}
	err := db.QueryRow(ctx, `SELECT seatmap_view_box FROM venue WHERE id = $1`, venueID).Scan(&sm.ViewBox)
	if errors.Is(err, pgx.ErrNoRows) {
		return sm, errVenueNotFound
	}
	if err != nil {
		return sm, err
	}
	rows, err := db.Query(ctx, `SELECT vs.id::text, vs.code, vs.name, vs.priority, vs.sort_order, vs.geometry, vs.color,
       s.row_label, s.seat_number, s.pos_in_row, s.x::float8, s.y::float8, coalesce((s.attributes->>'obstructed')::bool, false)
     FROM seat s JOIN venue_section vs ON vs.id = s.section_id
     WHERE s.venue_id = $1 AND NOT s.is_deleted
     ORDER BY vs.sort_order, vs.code, s.row_order, s.pos_in_row`, venueID)
	if err != nil {
		return sm, err
	}
	defer rows.Close()
	lastSec, lastRow := "", ""
	for rows.Next() {
		var secID, code, name, label string
		var priority, sortOrder int
		var geometry, color *string
		var seat SeatMapSeat
		var pos int
		if err := rows.Scan(&secID, &code, &name, &priority, &sortOrder, &geometry, &color, &label, &seat.Number, &pos,
			&seat.X, &seat.Y, &seat.Obstructed); err != nil {
			return sm, err
		}
		if secID != lastSec {
			sm.Sections = append(sm.Sections, SeatMapSection{Code: code, Name: name, Priority: priority, SortOrder: sortOrder,
				Geometry: geometry, Color: color})
			lastSec, lastRow = secID, ""
		}
		sec := &sm.Sections[len(sm.Sections)-1]
		if label != lastRow {
			sec.Rows = append(sec.Rows, SeatMapRow{Label: label})
			lastRow = label
		}
		row := &sec.Rows[len(sec.Rows)-1]
		if pos != len(row.Seats) { // pos only where it is not the index (aisles)
			seat.Pos = &pos
		}
		row.Seats = append(row.Seats, seat)
	}
	if err := rows.Err(); err != nil {
		return sm, err
	}
	rows.Close()
	// zones have no seats: read them on their own and put them in map order
	zrows, err := db.Query(ctx, `SELECT code, name, priority, sort_order, geometry, color FROM venue_section
     WHERE venue_id = $1 AND is_zone ORDER BY sort_order, code`, venueID)
	if err != nil {
		return sm, err
	}
	defer zrows.Close()
	for zrows.Next() {
		z := SeatMapSection{Zone: true}
		if err := zrows.Scan(&z.Code, &z.Name, &z.Priority, &z.SortOrder, &z.Geometry, &z.Color); err != nil {
			return sm, err
		}
		sm.Sections = append(sm.Sections, z)
	}
	if err := zrows.Err(); err != nil {
		return sm, err
	}
	sort.SliceStable(sm.Sections, func(i, j int) bool {
		a, b := sm.Sections[i], sm.Sections[j]
		if a.SortOrder != b.SortOrder {
			return a.SortOrder < b.SortOrder
		}
		return a.Code < b.Code
	})
	if len(sm.Sections) == 0 {
		return sm, fail(404, "SEATMAP_MISSING", "This venue has no seat map.", nil)
	}
	return sm, nil
}

// materialize copies the venue's seats into the show (01 §2.3): every seat blocked/UNASSIGNED until a ticket
// type is assigned. The drawing is snapshotted too (show.seatmap_view_box, show_section), so a later import
// never redraws a materialized show. Only while the event is a DRAFT (409 EVENT_NOT_DRAFT) and nothing is
// held or sold.
func (m *Module) materialize(ctx context.Context, r *http.Request, staff string, b *in) (int, any, error) {
	showID, err := pathID(r, errShowNotFound)
	if err != nil {
		return 0, nil, err
	}
	b.only()
	if len(b.issues) > 0 {
		return 0, nil, nil
	}
	var out map[string]any
	err = m.repo.tx(ctx, func(t pgx.Tx) error {
		eventID, evStatus, status, err := lockShow(ctx, t, showID)
		if err != nil {
			return err
		}
		if evStatus != "DRAFT" {
			return fail(409, "EVENT_NOT_DRAFT", "Seats can only be (re)created while the event is a draft.", map[string]any{"status": evStatus})
		}
		if status != "SCHEDULED" {
			return fail(409, "SHOW_NOT_EDITABLE", "Only a scheduled show gets seats.", map[string]any{"status": status})
		}
		var venueID string
		var version int
		if err := t.QueryRow(ctx, `SELECT v.id::text, v.seatmap_version FROM show s JOIN venue v ON v.id = s.venue_id
           WHERE s.id = $1 FOR SHARE OF v`, showID).Scan(&venueID, &version); err != nil {
			return err
		}
		if err := seatsInUse(ctx, t, showID); err != nil {
			return err
		}
		var seats, zones int
		if err := t.QueryRow(ctx, `SELECT (SELECT count(*) FROM seat WHERE venue_id = $1 AND NOT is_deleted),
             (SELECT count(*) FROM venue_section WHERE venue_id = $1 AND is_zone)`, venueID).Scan(&seats, &zones); err != nil {
			return err
		}
		if seats == 0 && zones == 0 {
			return fail(422, "SEATMAP_MISSING", "The venue has no seat map: upload one first.", nil)
		}
		// a zone a ticket type sells must still be in the venue's map (the snapshot is redrawn from it)
		var lost []string
		if err := t.QueryRow(ctx, `SELECT coalesce(array_agg(tt.zone_code ORDER BY tt.zone_code), '{}') FROM ticket_type tt
             WHERE tt.show_id = $1 AND tt.zone_code IS NOT NULL
               AND NOT EXISTS (SELECT 1 FROM venue_section vs WHERE vs.venue_id = $2 AND vs.is_zone AND vs.code = tt.zone_code)`,
			showID, venueID).Scan(&lost); err != nil {
			return err
		}
		if len(lost) > 0 {
			return fail(409, "ZONE_IN_USE", "Ticket types sell zones the venue's map no longer has.", map[string]any{"zones": lost})
		}
		if _, err := t.Exec(ctx, `DELETE FROM show_seat WHERE show_id = $1`, showID); err != nil {
			if isFK(err) { // refunded order items still point at the old seats
				return fail(409, "SEATS_IN_USE", "Orders refer to this show's seats.", nil)
			}
			return err
		}
		tag, err := t.Exec(ctx, `INSERT INTO show_seat (id, show_id, seat_id, idx, section_id, row_label, seat_number,
             row_order, pos_in_row, rank, status, block_reason, x, y)
           SELECT gen_random_uuid(), $1, s.id,
                  (row_number() OVER (ORDER BY vs.sort_order, vs.code, s.row_order, s.pos_in_row) - 1)::int,
                  s.section_id, s.row_label, s.seat_number, s.row_order, s.pos_in_row,
                  vs.priority * 1000000 + s.row_order * 1000
                    + least(999, abs(s.pos_in_row - (min(s.pos_in_row) OVER w + max(s.pos_in_row) OVER w) / 2.0)::int * 2)
                    + CASE WHEN (s.attributes->>'obstructed')::bool THEN 500 ELSE 0 END,
                  'blocked', 'UNASSIGNED', s.x, s.y
             FROM seat s JOIN venue_section vs ON vs.id = s.section_id
            WHERE s.venue_id = $2 AND NOT s.is_deleted
           WINDOW w AS (PARTITION BY s.section_id, s.row_label)`, showID, venueID)
		if err != nil {
			return err
		}
		if _, err := t.Exec(ctx, `DELETE FROM show_section WHERE show_id = $1`, showID); err != nil {
			return err
		}
		if _, err := t.Exec(ctx, `INSERT INTO show_section (show_id, section_id, code, name, geometry, color, sort_order, is_zone)
           SELECT $1, vs.id, vs.code, vs.name, vs.geometry, vs.color, vs.sort_order, vs.is_zone FROM venue_section vs
            WHERE vs.id IN (SELECT DISTINCT section_id FROM show_seat WHERE show_id = $1)
               OR (vs.venue_id = $2 AND vs.is_zone)`, showID, venueID); err != nil {
			return err
		}
		if _, err := t.Exec(ctx, `UPDATE show SET has_seating = $3, seats_materialized_at = now(), updated_at = now(),
             seatmap_view_box = (SELECT seatmap_view_box FROM venue WHERE id = $2)
           WHERE id = $1`, showID, venueID, tag.RowsAffected() > 0); err != nil {
			return err
		}
		out = map[string]any{"seats": tag.RowsAffected(), "zones": zones, "seatmapVersion": version}
		if err := audit(ctx, t, staff, "CATALOG_SEATS_MATERIALIZE", showID, out); err != nil {
			return err
		}
		return emitState(ctx, t, eventID) // the show's seatmap_view_box is part of the snapshot
	})
	return 200, out, err
}

func seatsInUse(ctx context.Context, t pgx.Tx, showID string) error {
	var n int
	if err := t.QueryRow(ctx, `SELECT count(*) FROM show_seat WHERE show_id = $1 AND status IN ('held', 'sold')`, showID).Scan(&n); err != nil {
		return err
	}
	if n > 0 {
		return fail(409, "SEATS_IN_USE", "Seats of this show are held or sold.", map[string]any{"seats": n})
	}
	return nil
}

func isFK(err error) bool {
	var pe interface{ SQLState() string }
	return errors.As(err, &pe) && pe.SQLState() == "23503"
}

// assignSeats: POST /v1/admin/shows/{id}/seats/assign
//
//	{ticketTypeId, sectionCodes?, showSeatIds?} → seats blocked/UNASSIGNED or available get the (SEATED, same
//	show) ticket type and become available.
//	{block: true, showSeatIds} → available seats become blocked/ADMIN.
//
// Held / sold seats are never touched (skipped).
func (m *Module) assignSeats(ctx context.Context, r *http.Request, staff string, b *in) (int, any, error) {
	showID, err := pathID(r, errShowNotFound)
	if err != nil {
		return 0, nil, err
	}
	b.only("ticketTypeId", "sectionCodes", "showSeatIds", "block")
	blk, _ := b.boolean("block")
	isBlock := blk != nil && *blk
	codes := stringList(b, "sectionCodes", func(s string) bool { return sectionCodeRe.MatchString(s) })
	seatIDs := stringList(b, "showSeatIds", func(s string) bool { return uuidRe.MatchString(s) })
	var ttID *string
	if isBlock {
		if b.has("ticketTypeId") || b.has("sectionCodes") {
			b.bad("block", "takes showSeatIds only")
		}
		if len(seatIDs) == 0 {
			b.bad("showSeatIds", "required")
		}
	} else {
		ttID, _ = b.id("ticketTypeId", true)
		if len(codes) == 0 && len(seatIDs) == 0 {
			b.bad("sectionCodes", "sectionCodes or showSeatIds required")
		}
	}
	if len(b.issues) > 0 {
		return 0, nil, nil
	}
	for i := range seatIDs {
		seatIDs[i] = strings.ToLower(seatIDs[i])
	}
	var out map[string]any
	err = m.repo.tx(ctx, func(t pgx.Tx) error {
		_, evStatus, status, err := lockShow(ctx, t, showID)
		if err != nil {
			return err
		}
		if err := editableEvent(evStatus); err != nil {
			return err
		}
		if status != "SCHEDULED" {
			return fail(409, "SHOW_NOT_EDITABLE", "Seats of a cancelled or ended show cannot change.", map[string]any{"status": status})
		}
		var matched int
		var updated int64
		if isBlock {
			if err := t.QueryRow(ctx, `SELECT count(*) FROM show_seat WHERE show_id = $1 AND id = ANY($2::uuid[])`, showID, seatIDs).
				Scan(&matched); err != nil {
				return err
			}
			tag, err := t.Exec(ctx, `WITH s AS (SELECT id FROM show_seat WHERE show_id = $1 AND id = ANY($2::uuid[]) AND status = 'available'
                 ORDER BY id FOR UPDATE)
               UPDATE show_seat t SET status = 'blocked', block_reason = 'ADMIN', version = t.version + 1, updated_at = now()
                 FROM s WHERE t.id = s.id AND t.status = 'available'`, showID, seatIDs)
			if err != nil {
				return err
			}
			updated = tag.RowsAffected()
		} else {
			var ttShow, mode, ttStatus string
			err := t.QueryRow(ctx, `SELECT show_id::text, mode::text, status FROM ticket_type WHERE id = $1`, *ttID).Scan(&ttShow, &mode, &ttStatus)
			if errors.Is(err, pgx.ErrNoRows) || err == nil && ttShow != showID {
				return errTTNotFound
			}
			if err != nil {
				return err
			}
			if mode != "SEATED" {
				return fail(422, "TICKET_TYPE_NOT_SEATED", "Seats take a SEATED ticket type.", map[string]any{"mode": mode})
			}
			if ttStatus != "ACTIVE" && ttStatus != "PAUSED" {
				return fail(409, "TICKET_TYPE_NOT_ACTIVE", "Seats take an active or paused ticket type.", map[string]any{"status": ttStatus})
			}
			const sel = `FROM show_seat ss LEFT JOIN venue_section vs ON vs.id = ss.section_id
              WHERE ss.show_id = $1 AND (vs.code = ANY($2::text[]) OR ss.id = ANY($3::uuid[]))`
			if err := t.QueryRow(ctx, `SELECT count(*) `+sel, showID, codes, seatIDs).Scan(&matched); err != nil {
				return err
			}
			tag, err := t.Exec(ctx, `WITH s AS (SELECT ss.id `+sel+`
                 AND (ss.status = 'available' OR (ss.status = 'blocked' AND ss.block_reason = 'UNASSIGNED'))
                 ORDER BY ss.id FOR UPDATE OF ss)
               UPDATE show_seat t SET ticket_type_id = $4, status = 'available', block_reason = NULL,
                      version = t.version + 1, updated_at = now()
                 FROM s WHERE t.id = s.id`, showID, codes, seatIDs, *ttID)
			if err != nil {
				return err
			}
			updated = tag.RowsAffected()
		}
		out = map[string]any{"updated": updated, "skipped": int64(matched) - updated}
		action := "CATALOG_SEATS_ASSIGN"
		if isBlock {
			action = "CATALOG_SEATS_BLOCK"
		}
		details := map[string]any{"updated": updated, "sectionCodes": codes, "showSeatIds": len(seatIDs)}
		if ttID != nil {
			details["ticketTypeId"] = *ttID
		}
		return audit(ctx, t, staff, action, showID, details)
	})
	return 200, out, err
}

// stringList reads an optional array of at most 50 000 strings that pass ok.
func stringList(b *in, key string, ok func(string) bool) []string {
	v, present := b.m[key]
	if !present {
		return []string{}
	}
	b.set[key] = true
	arr, isArr := v.([]any)
	if !isArr || len(arr) > 50_000 {
		b.bad(key, "must be an array")
		return []string{}
	}
	out := make([]string, 0, len(arr))
	for _, x := range arr {
		s, isStr := x.(string)
		if !isStr || !ok(s) {
			b.bad(key, "invalid item")
			return []string{}
		}
		out = append(out, s)
	}
	return out
}

// seatPublishGaps is the 01 §1.3 publish precondition for seats: a scheduled show selling a SEATED ticket
// type has materialized seats, and no seat is left blocked/UNASSIGNED (every seat not deliberately blocked
// has a ticket type).
func seatPublishGaps(ctx context.Context, t pgx.Tx, eventID string) ([]string, error) {
	var notMaterialized, unassigned int
	if err := t.QueryRow(ctx, `SELECT
       (SELECT count(*) FROM show s WHERE s.event_id = $1 AND s.status = 'SCHEDULED'
           AND EXISTS (SELECT 1 FROM ticket_type tt WHERE tt.show_id = s.id AND tt.mode = 'SEATED' AND tt.status = 'ACTIVE')
           AND NOT EXISTS (SELECT 1 FROM show_seat ss WHERE ss.show_id = s.id)),
       (SELECT count(*) FROM show_seat ss JOIN show s ON s.id = ss.show_id
         WHERE s.event_id = $1 AND s.status = 'SCHEDULED' AND ss.status = 'blocked' AND ss.block_reason = 'UNASSIGNED')`,
		eventID).Scan(&notMaterialized, &unassigned); err != nil {
		return nil, err
	}
	var gaps []string
	if notMaterialized > 0 {
		gaps = append(gaps, "SEATS_NOT_MATERIALIZED")
	}
	if unassigned > 0 {
		gaps = append(gaps, "SEATS_UNASSIGNED")
	}
	return gaps, nil
}
