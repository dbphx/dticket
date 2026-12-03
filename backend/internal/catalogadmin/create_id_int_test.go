//go:build int

package catalogadmin

import (
	"sync"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/stretchr/testify/require"
)

// GO-API-116 (ruling R8): an admin create of a show or a venue may carry a client id (the backoffice makes one
// per submission and reuses it on a retry). The same create sent twice, even at once, makes one row and both
// answers name it; the same id with other fields, or under another event, is 409 ID_CONFLICT. Without an id the
// server makes one (older clients).
func TestCreateWithClientIDIsIdempotent(t *testing.T) {
	e := startSeatEnv(t)
	now := time.Now()

	twice := func(path string, body map[string]any) [2]resp {
		var out [2]resp
		var wg sync.WaitGroup
		for i := range out {
			wg.Add(1)
			go func() { defer wg.Done(); out[i] = e.api("POST", path, body) }()
		}
		wg.Wait()
		return out
	}

	// venue
	vid := uuid.NewString()
	vbody := map[string]any{"id": vid, "name": "Nhà hát Hoà Bình", "provinceCode": "79"}
	for _, r := range twice("/v1/admin/venues", vbody) {
		require.Contains(t, []int{200, 201}, r.code, r.raw)
		require.Equal(t, vid, r.body["id"])
		require.Equal(t, "Nhà hát Hoà Bình", r.body["name"])
	}
	require.EqualValues(t, 1, e.scalar(`SELECT count(*) FROM venue WHERE id = $1`, vid))
	require.EqualValues(t, 1, e.scalar(`SELECT count(*) FROM audit_log WHERE action = 'CATALOG_VENUE_CREATE' AND target = $1`, vid))
	r := e.api("POST", "/v1/admin/venues", map[string]any{"id": vid, "name": "Nhà hát khác", "provinceCode": "79"})
	require.Equal(t, 409, r.code, r.raw)
	require.Equal(t, "ID_CONFLICT", r.errCode())
	require.Equal(t, 400, e.api("POST", "/v1/admin/venues", map[string]any{"id": "nope", "name": "X", "provinceCode": "79"}).code)

	// show
	eventID, _, _ := seatedShow(t, e, "tao-lai")
	sid := uuid.NewString()
	sbody := map[string]any{"id": sid, "venueId": e.venueID, "name": "Đêm 2",
		"startsAt": iso(now.Add(96 * time.Hour)), "endsAt": iso(now.Add(99 * time.Hour))}
	for _, r := range twice("/v1/admin/events/"+eventID+"/shows", sbody) {
		require.Contains(t, []int{200, 201}, r.code, r.raw)
		require.Equal(t, sid, r.body["id"])
	}
	require.EqualValues(t, 1, e.scalar(`SELECT count(*) FROM show WHERE id = $1`, sid))
	require.EqualValues(t, 1, e.scalar(`SELECT count(*) FROM audit_log WHERE action = 'CATALOG_SHOW_CREATE' AND target = $1`, sid))
	other := map[string]any{"id": sid, "venueId": e.venueID, "name": "Đêm 3",
		"startsAt": iso(now.Add(96 * time.Hour)), "endsAt": iso(now.Add(99 * time.Hour))}
	r = e.api("POST", "/v1/admin/events/"+eventID+"/shows", other)
	require.Equal(t, 409, r.code, r.raw)
	require.Equal(t, "ID_CONFLICT", r.errCode())
	event2, _, _ := seatedShow(t, e, "tao-lai-2")
	r = e.api("POST", "/v1/admin/events/"+event2+"/shows", sbody)
	require.Equal(t, 409, r.code, r.raw)
	require.Equal(t, "ID_CONFLICT", r.errCode())
	// a show id that is a venue's (another table) is just a new show: ids are per table
	r = e.api("POST", "/v1/admin/events/"+eventID+"/shows", map[string]any{"venueId": e.venueID,
		"startsAt": iso(now.Add(120 * time.Hour)), "endsAt": iso(now.Add(121 * time.Hour))})
	require.Equal(t, 201, r.code, r.raw)
	require.NotEqual(t, sid, r.body["id"], "no id: the server makes one")
}
