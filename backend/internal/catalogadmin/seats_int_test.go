//go:build int

package catalogadmin

import (
	"encoding/json"
	"fmt"
	"log/slog"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/go-chi/chi/v5"
	"github.com/google/uuid"
	"github.com/stretchr/testify/require"

	"github.com/dticket/backend/internal/catalog"
	"github.com/dticket/backend/internal/commerce/commercehttp"
	"github.com/dticket/backend/internal/platform"
	"github.com/dticket/backend/internal/testkit"
	"github.com/dticket/backend/internal/wr/adapters"
)

// testCDN is MEDIA_PUBLIC_BASE_URL in the tests.
const testCDN = "http://cdn.test"

// startSeatEnv is startEnv with the public routes mounted too (commerce's GET /v1/shows/{id}/seats, catalog's
// GET /v1/events/{slug}, availability read from commerce's counters) and cover URLs on testCDN.
func startSeatEnv(t *testing.T) *env {
	base := testkit.StartPG(t)
	pool, err := platform.NewPGPool(bg, testkit.CatalogURL(t, base), 4, 3*time.Second)
	require.NoError(t, err)
	t.Cleanup(pool.Close)
	cpool, err := platform.NewPGPool(bg, base, 4, 3*time.Second)
	require.NoError(t, err)
	t.Cleanup(cpool.Close)
	r := chi.NewRouter()
	newAdmin(t, cpool, NewRepo(pool).WithMediaBase(testCDN)).Mount(r)
	catalog.New(catalog.NewRepo(pool).WithMediaBase(testCDN).WithAvailability(catalog.AvailabilityFromTables), slog.New(slog.DiscardHandler)).Mount(r)
	commercehttp.New(cpool, adapters.MockStaffAuth{}, slog.New(slog.DiscardHandler)).Mount(r) // GET /v1/shows/{id}/seats
	e := &env{h: r, pool: pool, commerce: cpool, poolURL: testkit.CatalogURL(t, base), categoryID: uuid.NewString(), venueID: uuid.NewString()}
	e.exec = func(sql string, args ...any) {
		_, err := pool.Exec(bg, sql, args...)
		require.NoError(t, err)
	}
	e.scalar = func(sql string, args ...any) any {
		var v any
		require.NoError(t, pool.QueryRow(bg, sql, args...).Scan(&v))
		return v
	}
	e.exec(`INSERT INTO category (id, name) VALUES ($1, 'Âm nhạc')`, e.categoryID)
	e.exec(`INSERT INTO venue (id, name, province_code) VALUES ($1, 'Nhà hát lớn', '01')`, e.venueID)
	return e
}

// gridMap: sections (codes) × rows × perRow shorthand seats with coordinates.
func gridMap(rows, perRow int, codes ...string) map[string]any {
	secs := []any{}
	for i, c := range codes {
		rs := []any{}
		for r := 0; r < rows; r++ {
			rs = append(rs, map[string]any{"label": string(rune('A' + r)), "count": perRow, "x": 100 + i*600, "y": 50 + r*30, "dx": 20})
		}
		secs = append(secs, map[string]any{"code": c, "name": "Khu " + c, "priority": i, "sortOrder": i,
			"geometry": fmt.Sprintf("M%d 0H%dV300H%dZ", i*600, i*600+500, i*600), "color": "#3b82f6", "rows": rs})
	}
	return map[string]any{"format": "seatmap/v1", "viewBox": []any{0, 0, 2000, 1500}, "sections": secs}
}

func mustJSON(v any) string {
	b, _ := json.Marshal(v)
	return string(b)
}

// seatedShow creates a DRAFT event (sale opening set) with one show at e.venueID and one SEATED ticket type.
func seatedShow(t *testing.T, e *env, slug string) (eventID, showID, ttID string) {
	now := time.Now()
	r := e.api("POST", "/v1/admin/events", map[string]any{"slug": slug, "title": "Hoà nhạc " + slug, "categoryId": e.categoryID,
		"organizerName": "x", "saleOpensAt": iso(now.Add(time.Hour)), "coverMediaId": e.readyMedia()})
	require.Equal(t, 201, r.code, r.raw)
	eventID = r.body["id"].(string)
	r = e.api("POST", "/v1/admin/events/"+eventID+"/shows", map[string]any{"venueId": e.venueID,
		"startsAt": iso(now.Add(72 * time.Hour)), "endsAt": iso(now.Add(75 * time.Hour))})
	require.Equal(t, 201, r.code, r.raw)
	showID = r.body["id"].(string)
	r = e.api("POST", "/v1/admin/shows/"+showID+"/ticket-types", map[string]any{"code": "VIP", "name": "Ghế VIP", "mode": "SEATED",
		"price": 900_000, "saleStartsAt": iso(now), "saleEndsAt": iso(now.Add(70 * time.Hour))})
	require.Equal(t, 201, r.code, r.raw)
	require.Equal(t, "SEATED", r.body["mode"])
	require.Nil(t, r.body["capacity"])
	ttID = r.body["id"].(string)
	return
}

func TestSeatMapImportMaterializeAssign(t *testing.T) {
	e := startSeatEnv(t)
	// 2 sections × 3 rows × 10, plus: an aisle after seat 5 in A/A (pos jumps), an explicit row Z in B with an
	// obstructed seat (M7)
	m := gridMap(3, 10, "A", "B")
	secs := m["sections"].([]any)
	secs[0].(map[string]any)["rows"].([]any)[0].(map[string]any)["aisleAfter"] = []any{"5"}
	b := secs[1].(map[string]any)
	b["rows"] = append(b["rows"].([]any), map[string]any{"label": "Z", "seats": []any{
		map[string]any{"number": "1", "x": 700, "y": 200, "obstructed": true}, map[string]any{"number": "2", "x": 720, "y": 200}}})
	in := mustJSON(m)
	path := "/v1/admin/venues/" + e.venueID + "/seatmap"
	require.Equal(t, 404, e.api("GET", path, nil).code, "no map yet")
	r := e.call("PUT", path, in, staff, "application/json")
	require.Equal(t, 200, r.code, r.raw)
	require.EqualValues(t, map[string]any{"version": 1.0, "sections": 2.0, "seats": 62.0, "zones": 0.0}, r.body)
	require.EqualValues(t, 62, e.scalar(`SELECT count(*) FROM seat WHERE venue_id = $1 AND NOT is_deleted`, e.venueID))
	require.EqualValues(t, 1, e.scalar(`SELECT count(*) FROM audit_log WHERE action = 'CATALOG_SEATMAP_IMPORT' AND target = $1
      AND details->>'seats' = '62'`, e.venueID))
	require.Equal(t, "4,6", e.scalar(`SELECT string_agg(pos_in_row::text, ',' ORDER BY pos_in_row) FROM seat s
      JOIN venue_section vs ON vs.id = s.section_id WHERE vs.code = 'A' AND s.row_label = 'A' AND s.seat_number IN ('5', '6')`), "aisle")

	// export = the input, normalised (explicit seats); it uploads back unchanged
	r = e.api("GET", path, nil)
	require.Equal(t, 200, r.code, r.raw)
	want, issues := ParseSeatMap([]byte(in))
	require.Empty(t, issues)
	got, issues := ParseSeatMap([]byte(r.raw))
	require.Empty(t, issues)
	require.Equal(t, want, got)

	// materialize: 62 show_seat, blocked/UNASSIGNED, coordinates copied
	_, showID, ttID := seatedShow(t, e, "hoa-nhac-ghe")
	r = e.api("POST", "/v1/admin/shows/"+showID+"/seats/materialize", nil)
	require.Equal(t, 200, r.code, r.raw)
	require.EqualValues(t, 62, r.body["seats"])
	require.EqualValues(t, 62, e.scalar(`SELECT count(*) FROM show_seat WHERE show_id = $1 AND status = 'blocked'
      AND block_reason = 'UNASSIGNED' AND ticket_type_id IS NULL AND x IS NOT NULL`, showID))
	require.EqualValues(t, true, e.scalar(`SELECT has_seating AND seats_materialized_at IS NOT NULL FROM show WHERE id = $1`, showID))
	// best seat: section A (priority 0), row A, middle
	require.Equal(t, "A/5", e.scalar(`SELECT row_label || '/' || seat_number FROM show_seat WHERE show_id = $1 ORDER BY rank, idx LIMIT 1`, showID))
	// M7: the obstructed seat ranks 500 worse than its twin at the same distance from the row centre
	require.EqualValues(t, 500, e.scalar(`SELECT (SELECT rank FROM show_seat WHERE show_id = $1 AND row_label = 'Z' AND seat_number = '1')
      - (SELECT rank FROM show_seat WHERE show_id = $1 AND row_label = 'Z' AND seat_number = '2')`, showID))

	// assign by section, then the rest by seat id
	r = e.api("POST", "/v1/admin/shows/"+showID+"/seats/assign", map[string]any{"ticketTypeId": ttID, "sectionCodes": []any{"A"}})
	require.Equal(t, 200, r.code, r.raw)
	require.EqualValues(t, 30, r.body["updated"])
	require.EqualValues(t, 30, e.scalar(`SELECT count(*) FROM show_seat WHERE show_id = $1 AND status = 'available' AND ticket_type_id = $2`, showID, ttID))
	r = e.api("POST", "/v1/admin/shows/"+showID+"/seats/assign", map[string]any{"ticketTypeId": ttID, "sectionCodes": []any{"B"}})
	require.Equal(t, 200, r.code, r.raw)
	require.EqualValues(t, 32, r.body["updated"])
	require.EqualValues(t, 62, e.scalar(`SELECT count(*) FROM show_seat WHERE show_id = $1 AND status = 'available'`, showID))

	// block one seat; an admin block stays when the section is assigned again (only UNASSIGNED / available move)
	one := e.scalar(`SELECT id::text FROM show_seat WHERE show_id = $1 ORDER BY idx LIMIT 1`, showID).(string)
	r = e.api("POST", "/v1/admin/shows/"+showID+"/seats/assign", map[string]any{"block": true, "showSeatIds": []any{one}})
	require.Equal(t, 200, r.code, r.raw)
	require.EqualValues(t, 1, r.body["updated"])
	require.Equal(t, "blocked/ADMIN", e.scalar(`SELECT status::text || '/' || block_reason FROM show_seat WHERE id = $1`, one))
	r = e.api("POST", "/v1/admin/shows/"+showID+"/seats/assign", map[string]any{"ticketTypeId": ttID, "showSeatIds": []any{one}})
	require.Equal(t, 200, r.code, r.raw)
	require.EqualValues(t, 0, r.body["updated"])
	require.EqualValues(t, 1, r.body["skipped"])
	require.EqualValues(t, 2, e.scalar(`SELECT version FROM show_seat WHERE id = $1`, one), "assign + block")
	e.exec(`UPDATE show_seat SET status = 'available', block_reason = NULL WHERE id = $1`, one)

	// refusals: GA ticket type, ticket type of another show, no selector, unknown key
	now := time.Now()
	r = e.api("POST", "/v1/admin/shows/"+showID+"/ticket-types", map[string]any{"code": "GA", "name": "Đứng", "price": 100_000,
		"capacity": 10, "saleStartsAt": iso(now), "saleEndsAt": iso(now.Add(70 * time.Hour))})
	require.Equal(t, 201, r.code, r.raw)
	gaID := r.body["id"].(string)
	r = e.api("POST", "/v1/admin/shows/"+showID+"/seats/assign", map[string]any{"ticketTypeId": gaID, "sectionCodes": []any{"A"}})
	require.Equal(t, 422, r.code, r.raw)
	require.Equal(t, "TICKET_TYPE_NOT_SEATED", r.errCode())
	_, show2, tt2 := seatedShow(t, e, "hoa-nhac-ghe-2")
	r = e.api("POST", "/v1/admin/shows/"+showID+"/seats/assign", map[string]any{"ticketTypeId": tt2, "sectionCodes": []any{"A"}})
	require.Equal(t, 404, r.code, r.raw)
	require.Equal(t, 400, e.api("POST", "/v1/admin/shows/"+showID+"/seats/assign", map[string]any{"ticketTypeId": ttID}).code)
	require.Equal(t, 400, e.api("POST", "/v1/admin/shows/"+showID+"/seats/assign", map[string]any{"ticketTypeId": ttID,
		"sectionCodes": []any{"A"}, "rows": 1}).code)
	require.Equal(t, 400, e.api("PATCH", "/v1/admin/ticket-types/"+ttID, map[string]any{"capacity": 5}).code, "SEATED has no capacity")
	// M5: a HIDDEN ticket type is not assignable
	require.Equal(t, 200, e.api("PATCH", "/v1/admin/ticket-types/"+ttID, map[string]any{"status": "HIDDEN"}).code)
	r = e.api("POST", "/v1/admin/shows/"+showID+"/seats/assign", map[string]any{"ticketTypeId": ttID, "sectionCodes": []any{"A"}})
	require.Equal(t, 409, r.code, r.raw)
	require.Equal(t, "TICKET_TYPE_NOT_ACTIVE", r.errCode())
	require.Equal(t, 200, e.api("PATCH", "/v1/admin/ticket-types/"+ttID, map[string]any{"status": "PAUSED"}).code)
	require.Equal(t, 200, e.api("POST", "/v1/admin/shows/"+showID+"/seats/assign", map[string]any{"ticketTypeId": ttID, "sectionCodes": []any{"A"}}).code, "paused is fine")
	// M4: a SEATED ticket type with seats assigned cannot be deleted (409, not a raw FK error)
	r = e.api("DELETE", "/v1/admin/ticket-types/"+ttID, nil)
	require.Equal(t, 409, r.code, r.raw)
	require.Equal(t, "TICKET_TYPE_IN_USE", r.errCode())

	// a held seat: materialize again → SEATS_IN_USE; nothing changed
	e.exec(`INSERT INTO hold (id, order_id, show_id, customer_id, expires_at, total_qty) VALUES ($1, $2, $3, $4, now() + interval '10 minutes', 1)`,
		uuid.NewString(), uuid.NewString(), showID, uuid.NewString())
	e.exec(`UPDATE show_seat SET status = 'held', hold_id = (SELECT id FROM hold WHERE show_id = $1) WHERE id = $2`, showID, one)
	r = e.api("POST", "/v1/admin/shows/"+showID+"/seats/materialize", nil)
	require.Equal(t, 409, r.code, r.raw)
	require.Equal(t, "SEATS_IN_USE", r.errCode())
	require.EqualValues(t, 62, e.scalar(`SELECT count(*) FROM show_seat WHERE show_id = $1`, showID))

	// a venue without seats
	e.exec(`INSERT INTO venue (id, name, province_code) VALUES ($1, 'Sân trống', '79')`, uuid.NewString())
	e.exec(`UPDATE show SET venue_id = (SELECT id FROM venue WHERE name = 'Sân trống') WHERE id = $1`, show2)
	r = e.api("POST", "/v1/admin/shows/"+show2+"/seats/materialize", nil)
	require.Equal(t, 422, r.code, r.raw)
	require.Equal(t, "SEATMAP_MISSING", r.errCode())

	// M5: a cancelled show's seats cannot be assigned
	require.Equal(t, 200, e.api("POST", "/v1/admin/shows/"+show2+"/cancel", nil).code)
	r = e.api("POST", "/v1/admin/shows/"+show2+"/seats/assign", map[string]any{"ticketTypeId": tt2, "sectionCodes": []any{"A"}})
	require.Equal(t, 409, r.code, r.raw)
	require.Equal(t, "SHOW_NOT_EDITABLE", r.errCode())
}

// Important 1: a materialized show keeps its drawing (view box, section outlines/names) when the venue's map is
// re-imported; re-materializing (only while the event is a draft, M6) picks up the new one.
func TestSeatMapSnapshotPerShow(t *testing.T) {
	e := startSeatEnv(t)
	path := "/v1/admin/venues/" + e.venueID + "/seatmap"
	require.Equal(t, 200, e.call("PUT", path, mustJSON(gridMap(1, 4, "A")), staff, "application/json").code)
	eventID, showID, ttID := seatedShow(t, e, "ban-chup")
	require.Equal(t, 200, e.api("POST", "/v1/admin/shows/"+showID+"/seats/materialize", nil).code)
	require.Equal(t, 200, e.api("POST", "/v1/admin/shows/"+showID+"/seats/assign", map[string]any{"ticketTypeId": ttID, "sectionCodes": []any{"A"}}).code)
	require.Equal(t, 200, e.api("POST", "/v1/admin/events/"+eventID+"/publish", nil).code)
	public := func(id string) string {
		rec := httptest.NewRecorder()
		e.h.ServeHTTP(rec, httptest.NewRequest("GET", "/v1/shows/"+id+"/seats", nil))
		require.Equal(t, 200, rec.Code, rec.Body.String())
		return rec.Body.String()
	}
	before := public(showID)
	require.Contains(t, before, `"viewBox":[0,0,2000,1500]`)
	require.Contains(t, before, `"name":"Khu A"`)

	next := gridMap(1, 4, "A")
	next["viewBox"] = []any{0, 0, 3000, 2000}
	sec := next["sections"].([]any)[0].(map[string]any)
	sec["name"], sec["geometry"], sec["color"] = "Khán đài A mới", "M0 0H900V900H0Z", "#ef4444"
	require.Equal(t, 200, e.call("PUT", path, mustJSON(next), staff, "application/json").code)
	require.Equal(t, before, public(showID), "the published show's map is its own snapshot")

	// M6: no re-materialize once published
	r := e.api("POST", "/v1/admin/shows/"+showID+"/seats/materialize", nil)
	require.Equal(t, 409, r.code, r.raw)
	require.Equal(t, "EVENT_NOT_DRAFT", r.errCode())

	// a draft show materialized after the import gets the new drawing; its event published to read it publicly
	ev2, show2, tt2 := seatedShow(t, e, "ban-chup-2")
	require.Equal(t, 200, e.api("POST", "/v1/admin/shows/"+show2+"/seats/materialize", nil).code)
	require.Equal(t, 200, e.api("POST", "/v1/admin/shows/"+show2+"/seats/materialize", nil).code, "again, while a draft")
	require.Equal(t, 200, e.api("POST", "/v1/admin/shows/"+show2+"/seats/assign", map[string]any{"ticketTypeId": tt2, "sectionCodes": []any{"A"}}).code)
	require.Equal(t, 200, e.api("POST", "/v1/admin/events/"+ev2+"/publish", nil).code)
	after := public(show2)
	require.Contains(t, after, `"viewBox":[0,0,3000,2000]`)
	require.Contains(t, after, `"name":"Khán đài A mới"`)
	require.Contains(t, after, `"geometry":"M0 0H900V900H0Z"`)
}

func TestSeatMapDryRunWritesNothing(t *testing.T) {
	e := startSeatEnv(t)
	path := "/v1/admin/venues/" + e.venueID + "/seatmap"
	r := e.call("PUT", path+"?dryRun=true", mustJSON(gridMap(2, 5, "A")), staff, "application/json")
	require.Equal(t, 200, r.code, r.raw)
	require.EqualValues(t, map[string]any{"version": 0.0, "sections": 1.0, "seats": 10.0, "zones": 0.0, "dryRun": true}, r.body)
	require.EqualValues(t, 0, e.scalar(`SELECT count(*) FROM seat`))
	require.EqualValues(t, 0, e.scalar(`SELECT count(*) FROM venue_section`))
	require.EqualValues(t, 0, e.scalar(`SELECT seatmap_version FROM venue WHERE id = $1`, e.venueID))
	require.EqualValues(t, 0, e.scalar(`SELECT count(*) FROM audit_log`))

	bad := gridMap(2, 5, "A")
	bad["format"] = "nope"
	r = e.call("PUT", path+"?dryRun=true", mustJSON(bad), staff, "application/json")
	require.Equal(t, 422, r.code, r.raw)
	require.Equal(t, "SEATMAP_INVALID", r.errCode())
	issues := r.body["error"].(map[string]any)["details"].(map[string]any)["issues"].([]any)
	require.Contains(t, issues, `format: must be "seatmap/v1"`)
	require.Equal(t, 404, e.call("PUT", "/v1/admin/venues/"+uuid.NewString()+"/seatmap?dryRun=true", mustJSON(gridMap(1, 1, "A")), staff, "application/json").code)
}

func TestSeatMapReplaceRefusedWhenSold(t *testing.T) {
	e := startSeatEnv(t)
	path := "/v1/admin/venues/" + e.venueID + "/seatmap"
	require.Equal(t, 200, e.call("PUT", path, mustJSON(gridMap(2, 5, "A", "B")), staff, "application/json").code)
	_, showID, ttID := seatedShow(t, e, "thay-so-do")
	require.Equal(t, 200, e.api("POST", "/v1/admin/shows/"+showID+"/seats/materialize", nil).code)
	require.Equal(t, 200, e.api("POST", "/v1/admin/shows/"+showID+"/seats/assign", map[string]any{"ticketTypeId": ttID,
		"sectionCodes": []any{"A", "B"}}).code)

	// replace while only materialized: allowed. Section A is reused (same code, same id), B dropped, C new. The
	// show keeps its own copy (commerce's show_seat / show_section, plan services-split Task 11: show_seat no
	// longer references the venue's seats), so the venue's old seats are deleted outright.
	publicMap := func() string {
		rec := httptest.NewRecorder()
		e.h.ServeHTTP(rec, httptest.NewRequest("GET", "/v1/shows/"+showID+"/seats", nil))
		return rec.Body.String()
	}
	e.exec(`UPDATE event SET status = 'PUBLISHED' WHERE id = (SELECT event_id FROM show WHERE id = $1)`, showID)
	e.project(t, e.scalar(`SELECT event_id::text FROM show WHERE id = $1`, showID).(string))
	before := publicMap()
	sectionA := e.scalar(`SELECT id::text FROM venue_section WHERE venue_id = $1 AND code = 'A'`, e.venueID)
	next := gridMap(1, 4, "A", "C")
	r := e.call("PUT", path, mustJSON(next), staff, "application/json")
	require.Equal(t, 200, r.code, r.raw)
	require.EqualValues(t, 2, r.body["version"])
	require.EqualValues(t, 8, e.scalar(`SELECT count(*) FROM seat WHERE venue_id = $1`, e.venueID), "the new seats only")
	require.EqualValues(t, 20, e.scalar(`SELECT count(*) FROM show_seat WHERE show_id = $1`, showID))
	require.Equal(t, sectionA, e.scalar(`SELECT id::text FROM venue_section WHERE venue_id = $1 AND code = 'A'`, e.venueID), "A reused")
	require.EqualValues(t, 2, e.scalar(`SELECT count(*) FROM venue_section WHERE venue_id = $1`, e.venueID), "A and C; B dropped")
	require.Equal(t, before, publicMap(), "the materialized show keeps its own seat map")
	got, issues := ParseSeatMap([]byte(e.api("GET", path, nil).raw))
	require.Empty(t, issues)
	want, _ := ParseSeatMap([]byte(mustJSON(next)))
	require.Equal(t, want, got, "the export is the new map only")

	// a third import: C goes too
	require.Equal(t, 200, e.call("PUT", path, mustJSON(gridMap(1, 2, "A")), staff, "application/json").code)
	require.EqualValues(t, 0, e.scalar(`SELECT count(*) FROM venue_section WHERE venue_id = $1 AND code = 'C'`, e.venueID))
	require.EqualValues(t, 2, e.scalar(`SELECT count(*) FROM seat WHERE venue_id = $1`, e.venueID))

	// a sold seat at a show of this venue: replacing is refused
	e.exec(`UPDATE show_seat SET status = 'sold', order_id = $2 WHERE id = (SELECT id FROM show_seat WHERE show_id = $1 ORDER BY idx LIMIT 1)`,
		showID, uuid.NewString())
	r = e.call("PUT", path, mustJSON(gridMap(1, 3, "A")), staff, "application/json")
	require.Equal(t, 409, r.code, r.raw)
	require.Equal(t, "SEATMAP_IN_USE", r.errCode())
	require.EqualValues(t, 3, e.scalar(`SELECT seatmap_version FROM venue WHERE id = $1`, e.venueID))
	r = e.call("PUT", path+"?dryRun=true", mustJSON(gridMap(1, 3, "A")), staff, "application/json")
	require.Equal(t, 409, r.code, "the dry run tells too")
}

func TestSeatMapTooLarge413(t *testing.T) {
	e := startSeatEnv(t)
	path := "/v1/admin/venues/" + e.venueID + "/seatmap"
	big := `{"format":"seatmap/v1","pad":"` + strings.Repeat("x", SeatMapMaxBytes) + `"}`
	r := e.call("PUT", path, big, staff, "application/json")
	require.Equal(t, 413, r.code, r.raw[:min(200, len(r.raw))])
	require.Equal(t, "PAYLOAD_TOO_LARGE", r.errCode())
	r = e.call("PUT", path, mustJSON(gridMap(1, 1, "A")), staff, "text/plain")
	require.Equal(t, 415, r.code)
	require.Equal(t, 401, e.call("PUT", path, mustJSON(gridMap(1, 1, "A")), "", "application/json").code)
	require.EqualValues(t, 0, e.scalar(`SELECT count(*) FROM seat`))
}

func TestPublishNeedsAssignedSeats(t *testing.T) {
	e := startSeatEnv(t)
	require.Equal(t, 200, e.call("PUT", "/v1/admin/venues/"+e.venueID+"/seatmap", mustJSON(gridMap(3, 10, "A", "B")), staff, "application/json").code)
	eventID, showID, ttID := seatedShow(t, e, "can-ghe")
	missing := func() []any {
		r := e.api("POST", "/v1/admin/events/"+eventID+"/publish", nil)
		require.Equal(t, 409, r.code, r.raw)
		require.Equal(t, "PUBLISH_PRECONDITION", r.errCode())
		return r.body["error"].(map[string]any)["details"].(map[string]any)["missing"].([]any)
	}
	require.Equal(t, []any{"SEATS_NOT_MATERIALIZED"}, missing())
	require.Equal(t, 200, e.api("POST", "/v1/admin/shows/"+showID+"/seats/materialize", nil).code)
	require.Equal(t, []any{"SEATS_UNASSIGNED"}, missing())
	require.Equal(t, 200, e.api("POST", "/v1/admin/shows/"+showID+"/seats/assign", map[string]any{"ticketTypeId": ttID, "sectionCodes": []any{"A"}}).code)
	require.Equal(t, []any{"SEATS_UNASSIGNED"}, missing(), "section B still unpriced")

	// the public seat map is not served for a draft
	rec := httptest.NewRecorder()
	e.h.ServeHTTP(rec, httptest.NewRequest("GET", "/v1/shows/"+showID+"/seats", nil))
	require.Equal(t, 404, rec.Code)

	// kill the B seats instead of pricing them: blocked seats do not need a ticket type
	e.exec(`UPDATE show_seat SET status = 'blocked', block_reason = 'KILL' WHERE show_id = $1 AND block_reason = 'UNASSIGNED'
      AND section_id = (SELECT id FROM venue_section WHERE code = 'B')`, showID)
	r := e.api("POST", "/v1/admin/events/"+eventID+"/publish", nil)
	require.Equal(t, 200, r.code, r.raw)

	// one seat held → unavailable to the public; the public map never says held / sold / blocked
	e.exec(`INSERT INTO hold (id, order_id, show_id, customer_id, expires_at, total_qty) VALUES ($1, $2, $3, $4, now() + interval '10 minutes', 1)`,
		uuid.NewString(), uuid.NewString(), showID, uuid.NewString())
	e.exec(`UPDATE show_seat SET status = 'held', hold_id = (SELECT id FROM hold WHERE show_id = $1)
      WHERE id = (SELECT id FROM show_seat WHERE show_id = $1 AND status = 'available' ORDER BY idx LIMIT 1)`, showID)
	rec = httptest.NewRecorder()
	e.h.ServeHTTP(rec, httptest.NewRequest("GET", "/v1/shows/"+showID+"/seats", nil))
	require.Equal(t, 200, rec.Code, rec.Body.String())
	require.Equal(t, "public, max-age=2", rec.Header().Get("Cache-Control"))
	var body struct {
		ViewBox  []int            `json:"viewBox"`
		Sections []map[string]any `json:"sections"`
		Seats    []map[string]any `json:"seats"`
	}
	require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &body))
	require.Equal(t, []int{0, 0, 2000, 1500}, body.ViewBox)
	require.Len(t, body.Sections, 2)
	require.Equal(t, "A", body.Sections[0]["code"])
	for _, k := range []string{"id", "code", "name", "geometry", "color"} {
		require.Contains(t, body.Sections[0], k)
	}
	require.Len(t, body.Seats, 60)
	count := map[string]int{}
	for _, s := range body.Seats {
		count[s["status"].(string)]++
		for _, k := range []string{"id", "sectionId", "row", "number", "x", "y", "ticketTypeId", "status"} {
			require.Contains(t, s, k)
		}
	}
	require.Equal(t, map[string]int{"available": 29, "unavailable": 31}, count)
	require.Equal(t, "A", body.Seats[0]["row"])
	require.Equal(t, "1", body.Seats[0]["number"])
	require.Equal(t, ttID, body.Seats[0]["ticketTypeId"])
	rec = httptest.NewRecorder()
	e.h.ServeHTTP(rec, httptest.NewRequest("GET", "/v1/shows/"+uuid.NewString()+"/seats", nil))
	require.Equal(t, 404, rec.Code)
	require.Contains(t, rec.Body.String(), "SHOW_NOT_FOUND")
}
