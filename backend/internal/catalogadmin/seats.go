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

	commercev1 "github.com/dticket/backend/gen/dticket/commerce/v1"
	commonv1 "github.com/dticket/backend/gen/dticket/common/v1"
)

// Seat maps (spec 01 §2): staff upload a seatmap/v1 JSON file per venue (no visual editor), materialize it
// into a show's show_seat snapshot (01 §2.3), then price seats by assigning a SEATED ticket type (01 §2.4).
//
// A show's seats are commerce's (show_seat, show_section; plan services-split Task 11): materialize sends the
// venue's layout to InventoryAdminService.MaterializeSeats, assign calls AssignSeats, and the seat map import
// asks CountCommittedSeatsByVenue whether a show of the venue has seats held or sold. Commerce applies them
// under its own locks (sale_event → sale_show FOR UPDATE, so they wait for holds in flight; assign then locks
// the show_seat rows ↑ id). Catalog's own rows: the seat map PUT locks the venue FOR UPDATE; materialize calls
// commerce, then records has_seating and the view box under event → show FOR UPDATE (lockShow) and the venue
// FOR SHARE.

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
	if err := m.repo.pool.QueryRow(ctx, `SELECT 1 FROM venue WHERE id = $1`, venueID).Scan(new(int)); errors.Is(err, pgx.ErrNoRows) {
		return 0, nil, errVenueNotFound
	} else if err != nil {
		return 0, nil, err
	}
	// held / sold seats of the venue's shows (commerce's): a replaced map never redraws them, but staff must not
	// change a map buyers are holding seats of
	var inUse int64
	if err := m.invRead(ctx, func(ctx context.Context) error {
		c, err := m.inv.CountCommittedSeatsByVenue(ctx, &commercev1.CountCommittedSeatsByVenueRequest{VenueId: venueID})
		inUse = c.GetHeld() + c.GetSold()
		return err
	}); err != nil {
		return 0, nil, err
	}
	if inUse > 0 {
		return 0, nil, fail(409, "SEATMAP_IN_USE", "Seats of a show at this venue are held or sold.", map[string]any{"seats": inUse})
	}
	err = m.repo.tx(ctx, func(t pgx.Tx) error {
		var version int
		err := t.QueryRow(ctx, `SELECT seatmap_version FROM venue WHERE id = $1 FOR UPDATE`, venueID).Scan(&version)
		if errors.Is(err, pgx.ErrNoRows) {
			return errVenueNotFound
		}
		if err != nil {
			return err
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

// replaceSeatMap: the venue's seats are replaced (a materialized show keeps its own copy, commerce's
// show_seat / show_section, until it is re-materialized); a section whose code is still in the map is reused
// (updated, same id), the others are deleted, new ones inserted; then the new seats.
func replaceSeatMap(ctx context.Context, t pgx.Tx, venueID string, sm SeatMap) (int, error) {
	codes := make([]string, 0, len(sm.Sections))
	for _, sec := range sm.Sections {
		codes = append(codes, sec.Code)
	}
	if _, err := t.Exec(ctx, `DELETE FROM seat WHERE venue_id = $1`, venueID); err != nil {
		return 0, err
	}
	if _, err := t.Exec(ctx, `DELETE FROM venue_section WHERE venue_id = $1 AND (code IS NULL OR NOT (code = ANY($2::text[])))`,
		venueID, codes); err != nil {
		return 0, err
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
// type is assigned. The drawing is snapshotted too (the view box, the sections), so a later import never
// redraws a materialized show. Only while the event is a DRAFT (409 EVENT_NOT_DRAFT) and nothing is held or
// sold. Catalog builds the layout from the venue map (seat order and best-available rank) and commerce
// replaces the show's seats with it (MaterializeSeats, after the same checks outside a transaction; commerce
// checks the draft and the held / sold seats under its locks); then catalog's transaction records has_seating
// and the view box (in the snapshot). A repeat after a failure of catalog's transaction materializes again.
func (m *Module) materialize(ctx context.Context, r *http.Request, staff string, b *in) (int, any, error) {
	showID, err := pathID(r, errShowNotFound)
	if err != nil {
		return 0, nil, err
	}
	b.only()
	if len(b.issues) > 0 {
		return 0, nil, nil
	}
	check := func(evStatus, status string) error {
		if evStatus != "DRAFT" {
			return fail(409, "EVENT_NOT_DRAFT", "Seats can only be (re)created while the event is a draft.", map[string]any{"status": evStatus})
		}
		if status != "SCHEDULED" {
			return fail(409, "SHOW_NOT_EDITABLE", "Only a scheduled show gets seats.", map[string]any{"status": status})
		}
		return nil
	}
	_, evStatus, status, err := m.repo.showState(ctx, showID)
	if err != nil {
		return 0, nil, err
	}
	if err := check(evStatus, status); err != nil {
		return 0, nil, err
	}
	l, err := m.repo.layout(ctx, showID)
	if err != nil {
		return 0, nil, err
	}
	var count int64
	if err := m.invWrite(ctx, staff, func(ctx context.Context, actor *commonv1.Actor) error {
		res, err := m.inv.MaterializeSeats(ctx, &commercev1.MaterializeSeatsRequest{ShowId: showID, Seats: l.seats, Sections: l.sections,
			ViewBox: l.viewBox, Actor: actor})
		count = res.GetCount()
		return err
	}); err != nil {
		return 0, nil, err
	}
	var out map[string]any
	err = m.repo.tx(ctx, func(t pgx.Tx) error {
		eventID, evStatus, status, err := lockShow(ctx, t, showID)
		if err != nil {
			return err
		}
		if err := check(evStatus, status); err != nil {
			return err
		}
		var version int
		if err := t.QueryRow(ctx, `SELECT v.seatmap_version FROM show s JOIN venue v ON v.id = s.venue_id
           WHERE s.id = $1 FOR SHARE OF v`, showID).Scan(&version); err != nil {
			return err
		}
		if _, err := t.Exec(ctx, `UPDATE show SET has_seating = $3, seats_materialized_at = now(), updated_at = now(),
             seatmap_view_box = $2 WHERE id = $1`, showID, nilIfEmpty(l.viewBox), count > 0); err != nil {
			return err
		}
		out = map[string]any{"seats": count, "zones": l.zones, "seatmapVersion": version}
		if err := audit(ctx, t, staff, "CATALOG_SEATS_MATERIALIZE", showID, out); err != nil {
			return err
		}
		return emitState(ctx, t, eventID) // the show's seatmap_view_box is part of the snapshot
	})
	return 200, out, err
}

func nilIfEmpty(v []int32) []int32 {
	if len(v) == 0 {
		return nil
	}
	return v
}

// showLayout is what a show gets from its venue's live seat map.
type showLayout struct {
	seats    []*commercev1.LayoutSeat
	sections []*commercev1.ShowSection
	viewBox  []int32
	zones    int
}

// layout reads the venue map of the show (catalog's seat / venue_section): its live seats in map order (idx)
// with their best-available rank (01 §2.6: section priority, row, distance from the row centre, +500
// obstructed), the sections they are in plus the venue's zones, and the view box. No seats and no zones: 422
// SEATMAP_MISSING; a zone a ticket type sells that the map no longer has: 409 ZONE_IN_USE.
func (r *Repo) layout(ctx context.Context, showID string) (showLayout, error) {
	var l showLayout
	var venueID string
	if err := r.pool.QueryRow(ctx, `SELECT v.id::text, coalesce(v.seatmap_view_box, '{}') FROM show s JOIN venue v ON v.id = s.venue_id
       WHERE s.id = $1`, showID).Scan(&venueID, &l.viewBox); err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			return l, errShowNotFound
		}
		return l, err
	}
	rows, err := r.pool.Query(ctx, `SELECT s.id::text, s.section_id::text, s.row_label, s.seat_number, s.row_order, s.pos_in_row,
         (row_number() OVER (ORDER BY vs.sort_order, vs.code, s.row_order, s.pos_in_row) - 1)::int,
         (vs.priority * 1000000 + s.row_order * 1000
           + least(999, abs(s.pos_in_row - (min(s.pos_in_row) OVER w + max(s.pos_in_row) OVER w) / 2.0)::int * 2)
           + CASE WHEN (s.attributes->>'obstructed')::bool THEN 500 ELSE 0 END)::int,
         s.x::float8, s.y::float8
       FROM seat s JOIN venue_section vs ON vs.id = s.section_id
      WHERE s.venue_id = $1 AND NOT s.is_deleted
     WINDOW w AS (PARTITION BY s.section_id, s.row_label)
      ORDER BY 7`, venueID)
	if err != nil {
		return l, err
	}
	l.seats, err = pgx.CollectRows(rows, func(row pgx.CollectableRow) (*commercev1.LayoutSeat, error) {
		x := &commercev1.LayoutSeat{}
		return x, row.Scan(&x.SeatId, &x.SectionId, &x.RowLabel, &x.SeatNumber, &x.RowOrder, &x.PosInRow, &x.Idx, &x.Rank, &x.X, &x.Y)
	})
	if err != nil {
		return l, err
	}
	srows, err := r.pool.Query(ctx, `SELECT vs.id::text, coalesce(vs.code, ''), vs.name, vs.geometry, vs.color, vs.sort_order, vs.is_zone
       FROM venue_section vs WHERE vs.venue_id = $1
        AND (vs.is_zone OR EXISTS (SELECT 1 FROM seat s WHERE s.section_id = vs.id AND NOT s.is_deleted))
      ORDER BY vs.sort_order, vs.code`, venueID)
	if err != nil {
		return l, err
	}
	l.sections, err = pgx.CollectRows(srows, func(row pgx.CollectableRow) (*commercev1.ShowSection, error) {
		x := &commercev1.ShowSection{}
		return x, row.Scan(&x.SectionId, &x.Code, &x.Name, &x.Geometry, &x.Color, &x.SortOrder, &x.Zone)
	})
	if err != nil {
		return l, err
	}
	for _, sec := range l.sections {
		if sec.GetZone() {
			l.zones++
		}
	}
	if len(l.seats) == 0 && l.zones == 0 {
		return l, fail(422, "SEATMAP_MISSING", "The venue has no seat map: upload one first.", nil)
	}
	// a zone a ticket type sells must still be in the venue's map (the snapshot is redrawn from it)
	var lost []string
	if err := r.pool.QueryRow(ctx, `SELECT coalesce(array_agg(tt.zone_code ORDER BY tt.zone_code), '{}') FROM catalog_ticket_type_def tt
       WHERE tt.show_id = $1 AND tt.zone_code IS NOT NULL
         AND NOT EXISTS (SELECT 1 FROM venue_section vs WHERE vs.venue_id = $2 AND vs.is_zone AND vs.code = tt.zone_code)`,
		showID, venueID).Scan(&lost); err != nil {
		return l, err
	}
	if len(lost) > 0 {
		return l, fail(409, "ZONE_IN_USE", "Ticket types sell zones the venue's map no longer has.", map[string]any{"zones": lost})
	}
	return l, nil
}

// assignSeats: POST /v1/admin/shows/{id}/seats/assign
//
//	{ticketTypeId, sectionCodes?, showSeatIds?} → seats blocked/UNASSIGNED or available get the (SEATED, same
//	show) ticket type and become available.
//	{block: true, showSeatIds} → available seats become blocked/ADMIN.
//
// Held / sold seats are never touched (skipped). The seats are commerce's (AssignSeats); catalog checks the
// event and show first and audits after.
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
	_, evStatus, status, err := m.repo.showState(ctx, showID)
	if err != nil {
		return 0, nil, err
	}
	if err := editableEvent(evStatus); err != nil {
		return 0, nil, err
	}
	if status != "SCHEDULED" {
		return 0, nil, fail(409, "SHOW_NOT_EDITABLE", "Seats of a cancelled or ended show cannot change.", map[string]any{"status": status})
	}
	var res *commercev1.AssignSeatsResponse
	if err := m.invWrite(ctx, staff, func(ctx context.Context, actor *commonv1.Actor) error {
		var err error
		res, err = m.inv.AssignSeats(ctx, &commercev1.AssignSeatsRequest{ShowId: showID, SeatIds: seatIDs, SectionCodes: codes,
			TicketTypeId: ttID, Block: isBlock, Actor: actor})
		return err
	}); err != nil {
		return 0, nil, err
	}
	updated := res.GetUpdated()
	out := map[string]any{"updated": updated, "skipped": res.GetMatched() - updated}
	action := "CATALOG_SEATS_ASSIGN"
	if isBlock {
		action = "CATALOG_SEATS_BLOCK"
	}
	details := map[string]any{"updated": updated, "sectionCodes": codes, "showSeatIds": len(seatIDs)}
	if ttID != nil {
		details["ticketTypeId"] = *ttID
	}
	err = m.repo.tx(ctx, func(t pgx.Tx) error { return audit(ctx, t, staff, action, showID, details) })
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

// seatPublishGaps is the 01 §1.3 publish precondition for seats: a scheduled show selling an active SEATED
// ticket type has materialized seats, and no seat is left blocked/UNASSIGNED (every seat not deliberately
// blocked has a ticket type). The seats are commerce's (GetInventory); commerce unreachable: 503.
func (m *Module) seatPublishGaps(ctx context.Context, eventID string) ([]string, error) {
	rows, err := m.repo.pool.Query(ctx, `SELECT s.id::text,
         EXISTS (SELECT 1 FROM catalog_ticket_type_def tt WHERE tt.show_id = s.id AND tt.mode = 'SEATED' AND tt.status = 'ACTIVE')
       FROM show s WHERE s.event_id = $1 AND s.status = 'SCHEDULED' ORDER BY s.id`, eventID)
	if err != nil {
		return nil, err
	}
	seated := map[string]bool{}
	var ids []string
	var id string
	var hasSeated bool
	if _, err := pgx.ForEachRow(rows, []any{&id, &hasSeated}, func() error {
		ids, seated[id] = append(ids, id), hasSeated
		return nil
	}); err != nil {
		return nil, err
	}
	if len(ids) == 0 {
		return nil, nil
	}
	inv, ok := m.inventory(ctx, ids)
	if !ok {
		return nil, errInventoryUnavailable
	}
	seats := map[string]int64{}
	var unassigned int64
	for _, sh := range inv.GetShows() {
		seats[sh.GetShowId()] = sh.GetSeats()
		unassigned += sh.GetUnassigned()
	}
	var gaps []string
	for _, id := range ids {
		if seated[id] && seats[id] == 0 {
			gaps = append(gaps, "SEATS_NOT_MATERIALIZED")
			break
		}
	}
	if unassigned > 0 {
		gaps = append(gaps, "SEATS_UNASSIGNED")
	}
	return gaps, nil
}
