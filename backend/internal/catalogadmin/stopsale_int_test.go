//go:build int

package catalogadmin

import (
	"encoding/json"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/dticket/backend/internal/catalog"
	"github.com/dticket/backend/internal/inventory/availability"
)

// Stop sale ("Hết vé"): ON_SALE → SOLD_OUT with sale_stopped_at, resume back to ON_SALE; both audited, wrong
// states answer 409 INVALID_STATE_TRANSITION, and the public event shows SOLD_OUT with no ticket type on sale.
func TestStopAndResumeSale(t *testing.T) {
	e := startSeatEnv(t)
	id := gaEvent(t, e, "dung-ban")
	stop := func() resp { return e.api("POST", "/v1/admin/events/"+id+"/stop-sale", nil) }
	resume := func() resp { return e.api("POST", "/v1/admin/events/"+id+"/resume-sale", nil) }
	publicEvent := func() map[string]any {
		rec := e.public("dung-ban")
		require.Equal(t, 200, rec.Code, rec.Body.String())
		var b map[string]any
		require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &b))
		return b
	}
	onSale := func(b map[string]any) []bool {
		out := []bool{}
		for _, s := range b["shows"].([]any) {
			for _, tt := range s.(map[string]any)["ticketTypes"].([]any) {
				out = append(out, tt.(map[string]any)["onSale"].(bool))
			}
		}
		return out
	}

	// PUBLISHED: neither stop nor resume
	r := stop()
	require.Equal(t, 409, r.code, r.raw)
	require.Equal(t, "INVALID_STATE_TRANSITION", r.errCode())
	require.Equal(t, map[string]any{"from": "PUBLISHED", "to": "SOLD_OUT"}, r.body["error"].(map[string]any)["details"])
	require.Equal(t, 409, resume().code)

	require.Equal(t, 200, e.api("POST", "/v1/admin/events/"+id+"/start-sale", nil).code)
	require.Equal(t, []bool{true}, onSale(publicEvent()))
	r = resume()
	require.Equal(t, 409, r.code, "ON_SALE: nothing to resume")
	require.Equal(t, "INVALID_STATE_TRANSITION", r.errCode())

	// stop
	r = stop()
	require.Equal(t, 200, r.code, r.raw)
	require.Equal(t, "SOLD_OUT", r.body["status"])
	require.NotNil(t, r.body["saleStoppedAt"])
	require.Equal(t, 409, stop().code, "already stopped")
	b := publicEvent()
	require.Equal(t, "SOLD_OUT", b["status"])
	require.Equal(t, []bool{false}, onSale(b))
	r = e.api("GET", "/v1/admin/events/"+id, nil)
	require.NotNil(t, r.body["saleStoppedAt"])

	// resume
	r = resume()
	require.Equal(t, 200, r.code, r.raw)
	require.Equal(t, "ON_SALE", r.body["status"])
	require.Nil(t, r.body["saleStoppedAt"])
	b = publicEvent()
	require.Equal(t, "ON_SALE", b["status"])
	require.Equal(t, []bool{true}, onSale(b))

	// audit rows: who, what, from → to
	for _, c := range []struct{ action, from, to string }{
		{"CATALOG_EVENT_STOP_SALE", "ON_SALE", "SOLD_OUT"},
		{"CATALOG_EVENT_RESUME_SALE", "SOLD_OUT", "ON_SALE"},
	} {
		raw := e.scalar(`SELECT details::text FROM audit_log WHERE action = $1 AND target = $2 AND actor = $3`, c.action, id, staff).(string)
		var d map[string]any
		require.NoError(t, json.Unmarshal([]byte(raw), &d))
		require.Equal(t, map[string]any{"from": c.from, "to": c.to}, d, c.action)
	}
	require.EqualValues(t, 1, e.scalar(`SELECT count(*) FROM audit_log WHERE action = 'CATALOG_EVENT_STOP_SALE'`), "a refused stop writes nothing")

	// SOLD_OUT not set by a stop (sale_stopped_at NULL) is not resumable; a stopped event can still be cancelled
	e.exec(`UPDATE event SET status = 'SOLD_OUT' WHERE id = $1`, id)
	require.Equal(t, 409, resume().code)
	e.exec(`UPDATE event SET status = 'ON_SALE' WHERE id = $1`, id)
	require.Equal(t, 200, stop().code)
	r = e.api("POST", "/v1/admin/events/"+id+"/cancel", map[string]any{"reason": "dừng hẳn"})
	require.Equal(t, 200, r.code, r.raw)
	require.Equal(t, 409, resume().code, "CANCELLED is final")
	require.Equal(t, 404, e.api("POST", "/v1/admin/events/00000000-0000-4000-8000-000000000999/stop-sale", nil).code)
}

// Review focus 5: resuming a show whose capacity is exhausted reopens the event, but the show stays sold out
// by its inventory (available 0), not by the flag.
func TestResumeSaleKeepsInventorySoldOut(t *testing.T) {
	e := startSeatEnv(t)
	id := gaEvent(t, e, "het-ve-that")
	require.Equal(t, 200, e.api("POST", "/v1/admin/events/"+id+"/start-sale", nil).code)
	require.Equal(t, 200, e.api("POST", "/v1/admin/events/"+id+"/stop-sale", nil).code)
	e.exec(`UPDATE commerce.ticket_type SET sold_count = capacity WHERE show_id IN (SELECT id FROM show WHERE event_id = $1)`, id)
	r := e.api("POST", "/v1/admin/events/"+id+"/resume-sale", nil)
	require.Equal(t, 200, r.code, r.raw)
	// commerce's availability snapshot reaches catalog.availability_proj (publisher + catalog.availability
	// consumer; catalog reads commerce's counters only through it)
	shows, err := availability.ChangedShows(bg, e.commerce, time.Unix(0, 0))
	require.NoError(t, err)
	snaps, err := availability.Snapshot(bg, e.commerce, shows, time.Now().UnixMilli())
	require.NoError(t, err)
	for _, a := range snaps {
		_, err := catalog.ApplyAvailability(bg, e.pool, a)
		require.NoError(t, err)
	}
	rec := e.public("het-ve-that")
	var b map[string]any
	require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &b))
	require.Equal(t, "ON_SALE", b["status"])
	tt := b["shows"].([]any)[0].(map[string]any)["ticketTypes"].([]any)[0].(map[string]any)
	require.Equal(t, true, tt["onSale"])
	require.EqualValues(t, 0, tt["available"], "sold out by inventory")
}
