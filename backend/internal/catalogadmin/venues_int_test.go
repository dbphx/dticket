//go:build int

package catalogadmin

import (
	"testing"

	"github.com/stretchr/testify/require"
)

// Choosing a seat map for an event: venues are created in the backoffice, the venue list says which have a
// seat map, and the event view shows each show's sections with the ticket types they are priced as.
func TestVenueCreateAndSeatMapChoice(t *testing.T) {
	e := startSeatEnv(t)

	// create: validated, audited, listed with no seat map
	for _, bad := range []map[string]any{{}, {"name": "X"}, {"name": "  ", "provinceCode": "79"},
		{"name": "X", "provinceCode": "7"}, {"name": "X", "provinceCode": "ab"}, {"name": "X", "provinceCode": "79", "extra": 1}} {
		r := e.api("POST", "/v1/admin/venues", bad)
		require.Equal(t, 400, r.code, "%v: %s", bad, r.raw)
	}
	require.Equal(t, 401, e.call("POST", "/v1/admin/venues", map[string]any{"name": "X", "provinceCode": "79"}, "", "").code)
	r := e.api("POST", "/v1/admin/venues", map[string]any{"name": "  Nhà hát Bến Thành ", "provinceCode": "79"})
	require.Equal(t, 201, r.code, r.raw)
	venue := r.body["id"].(string)
	require.Equal(t, "Nhà hát Bến Thành", r.body["name"])
	require.EqualValues(t, 0, r.body["seats"])
	require.EqualValues(t, 1, e.scalar(`SELECT count(*) FROM audit_log WHERE action = 'CATALOG_VENUE_CREATE' AND target = $1`, venue))

	opts := func() map[string]map[string]any {
		r := e.api("GET", "/v1/admin/catalog/options", nil)
		require.Equal(t, 200, r.code, r.raw)
		out := map[string]map[string]any{}
		for _, v := range r.body["venues"].([]any) {
			out[v.(map[string]any)["id"].(string)] = v.(map[string]any)
		}
		for _, c := range r.body["categories"].([]any) {
			require.NotContains(t, c.(map[string]any), "seats") // categories carry no seat counts
		}
		return out
	}
	require.EqualValues(t, 0, opts()[venue]["seats"])

	// upload a map: the list counts its live seats and sections
	r = e.call("PUT", "/v1/admin/venues/"+e.venueID+"/seatmap", mustJSON(gridMap(2, 5, "A", "B")), staff, "application/json")
	require.Equal(t, 200, r.code, r.raw)
	o := opts()[e.venueID]
	require.EqualValues(t, 20, o["seats"])
	require.EqualValues(t, 2, o["sections"])

	// the event view: no sections before materialize; after, each with its seats and assigned ticket types
	eventID, showID, _ := seatedShow(t, e, "chon-so-do")
	show := func() map[string]any {
		r := e.api("GET", "/v1/admin/events/"+eventID, nil)
		require.Equal(t, 200, r.code, r.raw)
		return r.body["shows"].([]any)[0].(map[string]any)
	}
	require.Empty(t, show()["sections"])
	require.Equal(t, 200, e.api("POST", "/v1/admin/shows/"+showID+"/seats/materialize", nil).code)
	ttVIP := show()["ticketTypes"].([]any)[0].(map[string]any)["id"].(string)
	require.Equal(t, 200, e.api("POST", "/v1/admin/shows/"+showID+"/seats/assign",
		map[string]any{"ticketTypeId": ttVIP, "sectionCodes": []any{"A"}}).code)
	secs := show()["sections"].([]any)
	require.Len(t, secs, 2)
	a, b := secs[0].(map[string]any), secs[1].(map[string]any)
	require.Equal(t, "A", a["code"])
	require.Equal(t, "Khu A", a["name"])
	require.Equal(t, "M0 0H500V300H0Z", a["geometry"])
	require.Equal(t, []any{0.0, 0.0, 2000.0, 1500.0}, show()["seatmapViewBox"])
	require.EqualValues(t, 10, a["seats"])
	require.EqualValues(t, 10, a["assigned"])
	require.Equal(t, []any{"VIP"}, a["ticketTypes"])
	require.Equal(t, "B", b["code"])
	require.EqualValues(t, 0, b["assigned"])
	require.Equal(t, []any{}, b["ticketTypes"])
}
