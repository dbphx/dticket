//go:build int

package catalogadmin

import (
	"encoding/json"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
)

const zoneMap = `{"format":"seatmap/v1","viewBox":[0,0,1200,620],"sections":[
  {"code":"VIP1","name":"VIP 1","zone":true,"geometry":"M380 0H630V210H380Z","color":"#c4c2d0"},
  {"code":"A1","name":"Zone A1","zone":true,"geometry":"M380 230H630V380H380Z","color":"#cbd9e3"}]}`

// Zone tickets: a zone-only map, the show's snapshot, GA ticket types naming a zone, the public views.
func TestZoneTickets(t *testing.T) {
	e := startSeatEnv(t)
	path := "/v1/admin/venues/" + e.venueID + "/seatmap"
	r := e.call("PUT", path, zoneMap, staff, "application/json")
	require.Equal(t, 200, r.code, r.raw)
	require.EqualValues(t, map[string]any{"version": 1.0, "sections": 2.0, "seats": 0.0, "zones": 2.0}, r.body)
	// export: the zones come back as zones (no rows), and upload back unchanged
	r = e.api("GET", path, nil)
	require.Equal(t, 200, r.code, r.raw)
	secs := r.body["sections"].([]any)
	require.Len(t, secs, 2)
	require.Equal(t, true, secs[0].(map[string]any)["zone"])
	require.NotContains(t, secs[0].(map[string]any), "rows")
	got, issues := ParseSeatMap([]byte(r.raw))
	require.Empty(t, issues)
	want, _ := ParseSeatMap([]byte(zoneMap))
	require.Equal(t, want, got)
	// the venue list counts zones
	o := e.api("GET", "/v1/admin/catalog/options", nil)
	for _, v := range o.body["venues"].([]any) {
		if v.(map[string]any)["id"] == e.venueID {
			require.EqualValues(t, 2, v.(map[string]any)["zones"])
			require.EqualValues(t, 0, v.(map[string]any)["seats"])
		}
	}

	// a show at the venue; its snapshot has the two zones and no seats
	now := time.Now()
	r = e.api("POST", "/v1/admin/events", map[string]any{"slug": "fan-meeting-zones", "title": "Fan Meeting", "categoryId": e.categoryID,
		"organizerName": "x", "saleOpensAt": iso(now.Add(-time.Minute)), "coverMediaId": e.readyMedia()})
	require.Equal(t, 201, r.code, r.raw)
	eventID := r.body["id"].(string)
	r = e.api("POST", "/v1/admin/events/"+eventID+"/shows", map[string]any{"venueId": e.venueID,
		"startsAt": iso(now.Add(72 * time.Hour)), "endsAt": iso(now.Add(75 * time.Hour))})
	require.Equal(t, 201, r.code, r.raw)
	showID := r.body["id"].(string)
	sale := map[string]any{"saleStartsAt": iso(now.Add(-time.Minute)), "saleEndsAt": iso(now.Add(70 * time.Hour))}
	tt := func(body map[string]any) resp {
		for k, v := range sale {
			body[k] = v
		}
		return e.api("POST", "/v1/admin/shows/"+showID+"/ticket-types", body)
	}
	// before the show has its snapshot, no zone exists yet
	require.Equal(t, "ZONE_NOT_FOUND", tt(map[string]any{"code": "VIP1", "name": "VIP 1", "price": 6_000_000, "capacity": 50, "zoneCode": "VIP1"}).errCode())
	r = e.api("POST", "/v1/admin/shows/"+showID+"/seats/materialize", nil)
	require.Equal(t, 200, r.code, r.raw)
	require.EqualValues(t, 0, r.body["seats"])
	require.EqualValues(t, 2, r.body["zones"])
	require.EqualValues(t, false, e.scalar(`SELECT has_seating FROM show WHERE id = $1`, showID))
	require.EqualValues(t, 2, e.scalar(`SELECT count(*) FROM show_section WHERE show_id = $1 AND is_zone`, showID))

	r = tt(map[string]any{"code": "VIP1", "name": "VIP 1", "price": 6_000_000, "capacity": 50, "zoneCode": "VIP1"})
	require.Equal(t, 201, r.code, r.raw)
	require.Equal(t, "VIP1", r.body["zoneCode"])
	require.Equal(t, "GA", r.body["mode"])
	vipID := r.body["id"].(string)
	require.Equal(t, 400, tt(map[string]any{"code": "S", "name": "S", "price": 1, "mode": "SEATED", "zoneCode": "A1"}).code)
	require.Equal(t, "ZONE_NOT_FOUND", tt(map[string]any{"code": "X", "name": "X", "price": 1, "capacity": 1, "zoneCode": "NOPE"}).errCode())
	require.Equal(t, "ZONE_TAKEN", tt(map[string]any{"code": "VIP1B", "name": "VIP 1 bis", "price": 1, "capacity": 1, "zoneCode": "VIP1"}).errCode())
	r = tt(map[string]any{"code": "A1", "name": "Zone A1", "price": 3_700_000, "capacity": 100})
	require.Equal(t, 201, r.code, r.raw)
	require.Nil(t, r.body["zoneCode"])
	aID := r.body["id"].(string)
	// a PATCH sets the zone, another clears it, then sets it again
	r = e.api("PATCH", "/v1/admin/ticket-types/"+aID, map[string]any{"zoneCode": "A1"})
	require.Equal(t, 200, r.code, r.raw)
	require.Equal(t, "A1", r.body["zoneCode"])
	require.Equal(t, "ZONE_TAKEN", e.api("PATCH", "/v1/admin/ticket-types/"+vipID, map[string]any{"zoneCode": "A1"}).errCode())
	r = e.api("PATCH", "/v1/admin/ticket-types/"+aID, map[string]any{"zoneCode": nil})
	require.Equal(t, 200, r.code, r.raw)
	require.Nil(t, r.body["zoneCode"])
	require.Equal(t, 200, e.api("PATCH", "/v1/admin/ticket-types/"+aID, map[string]any{"zoneCode": "A1"}).code)

	// the event view: zone sections with the ticket type selling each
	ev := e.api("GET", "/v1/admin/events/"+eventID, nil)
	s0 := ev.body["shows"].([]any)[0].(map[string]any)
	byCode := map[string]map[string]any{}
	for _, x := range s0["sections"].([]any) {
		byCode[x.(map[string]any)["code"].(string)] = x.(map[string]any)
	}
	require.Equal(t, true, byCode["VIP1"]["zone"])
	require.Equal(t, []any{"VIP1"}, byCode["VIP1"]["ticketTypes"])
	require.Equal(t, []any{"A1"}, byCode["A1"]["ticketTypes"])
	require.EqualValues(t, 0, byCode["A1"]["seats"])

	// a new map that drops a zone a ticket type sells: the show's snapshot is not redrawn from it
	r = e.call("PUT", path, `{"format":"seatmap/v1","sections":[{"code":"VIP1","name":"VIP 1","zone":true,"geometry":"M0 0H1V1Z"}]}`, staff, "application/json")
	require.Equal(t, 200, r.code, r.raw)
	require.Equal(t, "ZONE_IN_USE", e.api("POST", "/v1/admin/shows/"+showID+"/seats/materialize", nil).errCode())
	require.Equal(t, 200, e.call("PUT", path, zoneMap, staff, "application/json").code)

	// published: the public event and seat map carry the zones
	r = e.api("POST", "/v1/admin/events/"+eventID+"/publish", nil)
	require.Equal(t, 200, r.code, r.raw)
	rec := e.public("fan-meeting-zones")
	require.Equal(t, 200, rec.Code, rec.Body.String())
	var pub struct {
		Shows []struct {
			ID          string `json:"id"`
			TicketTypes []struct {
				Code      string  `json:"code"`
				ZoneCode  *string `json:"zoneCode"`
				Available *int    `json:"available"`
			} `json:"ticketTypes"`
		} `json:"shows"`
	}
	require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &pub))
	zones := map[string]string{}
	for _, x := range pub.Shows[0].TicketTypes {
		require.NotNil(t, x.ZoneCode, x.Code)
		zones[x.Code] = *x.ZoneCode
		require.NotNil(t, x.Available)
	}
	require.Equal(t, map[string]string{"VIP1": "VIP1", "A1": "A1"}, zones)
	rec = httptest.NewRecorder()
	e.h.ServeHTTP(rec, httptest.NewRequest("GET", "/v1/shows/"+showID+"/seats", nil))
	require.Equal(t, 200, rec.Code, rec.Body.String())
	var seats struct {
		ViewBox  []int `json:"viewBox"`
		Sections []struct {
			Code     string  `json:"code"`
			Zone     bool    `json:"zone"`
			Geometry *string `json:"geometry"`
		} `json:"sections"`
		Seats []any `json:"seats"`
	}
	require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &seats))
	require.Equal(t, []int{0, 0, 1200, 620}, seats.ViewBox)
	require.Len(t, seats.Sections, 2)
	for _, s := range seats.Sections {
		require.True(t, s.Zone, s.Code)
		require.NotNil(t, s.Geometry)
	}
	require.Empty(t, seats.Seats)
}
