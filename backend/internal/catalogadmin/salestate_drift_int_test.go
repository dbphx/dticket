//go:build int

package catalogadmin

import (
	"context"
	"log/slog"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/go-chi/chi/v5"
	"github.com/prometheus/client_golang/prometheus/testutil"
	"github.com/stretchr/testify/require"
	"google.golang.org/grpc"

	commercev1 "github.com/dticket/backend/gen/dticket/commerce/v1"
	"github.com/dticket/backend/internal/orders/saleproj"
	"github.com/dticket/backend/internal/wr/adapters"
)

// cancelAfterCommand is a SaleStateService that runs the real command and then cancels the request's context:
// the client went away between commerce's commit and catalog's transaction.
type cancelAfterCommand struct {
	commercev1.SaleStateServiceClient
	cancel context.CancelFunc
}

func (c *cancelAfterCommand) StopSale(ctx context.Context, in *commercev1.StopSaleRequest, o ...grpc.CallOption) (*commercev1.StopSaleResponse, error) {
	r, err := c.SaleStateServiceClient.StopSale(ctx, in, o...)
	c.cancel()
	return r, err
}

func (c *cancelAfterCommand) CancelShow(ctx context.Context, in *commercev1.CancelShowRequest, o ...grpc.CallOption) (*commercev1.CancelShowResponse, error) {
	r, err := c.SaleStateServiceClient.CancelShow(ctx, in, o...)
	c.cancel()
	return r, err
}

// Final review I1: once commerce committed a sale command, catalog's transaction runs even if the request's
// context is cancelled (client disconnect, request deadline) — else commerce stops / cancels while catalog
// still sells. Stop-sale and show cancel (the two shapes: transition and cancelShow).
func TestSaleCommandSurvivesClientCancel(t *testing.T) {
	e := startSeatEnv(t)
	id := gaEvent(t, e, "roi-di")
	require.Equal(t, 200, e.api("POST", "/v1/admin/events/"+id+"/start-sale", nil).code)
	var extraShow string
	{
		now := time.Now()
		r := e.api("POST", "/v1/admin/events/"+id+"/shows", map[string]any{"venueId": e.venueID,
			"startsAt": iso(now.Add(96 * time.Hour)), "endsAt": iso(now.Add(99 * time.Hour))})
		require.Equal(t, 201, r.code, r.raw)
		extraShow = r.body["id"].(string)
	}
	sale := &cancelAfterCommand{SaleStateServiceClient: saleproj.LocalSaleState(e.commerce, slog.New(slog.DiscardHandler))}
	rt := chi.NewRouter()
	New(NewRepo(e.pool), adapters.MockStaffAuth{}, slog.New(slog.DiscardHandler)).
		WithSaleState(sale).WithSaleControl(saleproj.LocalSaleControl(e.commerce)).Mount(rt)
	call := func(path, body string) {
		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()
		sale.cancel = cancel
		req := httptest.NewRequest("POST", path, nil).WithContext(ctx)
		if body != "" {
			req = httptest.NewRequest("POST", path, strings.NewReader(body)).WithContext(ctx)
			req.Header.Set("Content-Type", "application/json")
		}
		req.Header.Set("X-Dev-Staff", staff)
		rt.ServeHTTP(httptest.NewRecorder(), req)
	}

	call("/v1/admin/events/"+id+"/stop-sale", "")
	require.Equal(t, true, e.scalar(`SELECT sale_stopped FROM commerce.sale_event WHERE id = $1`, id), "commerce committed")
	require.EqualValues(t, "SOLD_OUT", e.scalar(`SELECT status::text FROM event WHERE id = $1`, id), "catalog recorded it too")
	require.EqualValues(t, 1, e.scalar(`SELECT count(*) FROM outbox WHERE key = $1 AND type = 'catalog.event.sale_stopped'`, id))

	call("/v1/admin/shows/"+extraShow+"/cancel", `{"reason":"mưa"}`)
	require.EqualValues(t, "CANCELLED", e.scalar(`SELECT status FROM commerce.sale_show WHERE id = $1`, extraShow))
	require.EqualValues(t, "CANCELLED", e.scalar(`SELECT status::text FROM show WHERE id = $1`, extraShow), "catalog recorded the show cancel")
}

// Final review I1: a sale command commerce committed but catalog never recorded (catalog died between the two
// transactions) bumps no version; the drift check compares the sale state too, alerts P1, and converges catalog
// to commerce (the authority) for stop, resume, show cancel and event cancel. Catalog ahead of commerce is never
// converged automatically: it stays in dticket_projection_sale_state_drift.
func TestDriftConvergesSaleState(t *testing.T) {
	e := startSeatEnv(t)
	id := gaEvent(t, e, "lech-ban")
	require.Equal(t, 200, e.api("POST", "/v1/admin/events/"+id+"/start-sale", nil).code)
	now := time.Now()
	r := e.api("POST", "/v1/admin/events/"+id+"/shows", map[string]any{"venueId": e.venueID,
		"startsAt": iso(now.Add(96 * time.Hour)), "endsAt": iso(now.Add(99 * time.Hour))})
	require.Equal(t, 201, r.code, r.raw)
	extraShow := r.body["id"].(string)

	var buf syncBuffer
	m := New(NewRepo(e.pool), adapters.MockStaffAuth{}, slog.New(slog.NewJSONHandler(&buf, nil))).
		WithSaleState(saleproj.LocalSaleState(e.commerce, slog.New(slog.DiscardHandler))).WithSaleControl(saleproj.LocalSaleControl(e.commerce))
	cmd := &saleproj.Commands{Pool: e.commerce, Log: slog.New(slog.DiscardHandler)}
	settle := func() { e.exec(`UPDATE event SET updated_at = now() - interval '1 minute' WHERE id = $1`, id) }
	status := func() any { return e.scalar(`SELECT status::text FROM event WHERE id = $1`, id) }
	check := func() DriftReport {
		t.Helper()
		settle()
		rep, err := m.CheckDrift(bg)
		require.NoError(t, err)
		return rep
	}

	require.Empty(t, check().SaleState, "in step")

	// stop: commerce only
	_, err := cmd.StopSale(bg, id)
	require.NoError(t, err)
	v := e.stateVersion(t, id)
	rep := check()
	require.Equal(t, []string{id}, rep.SaleState)
	require.Empty(t, rep.SaleStateStill)
	require.Contains(t, buf.String(), `"alert":"P1"`)
	require.Contains(t, buf.String(), "sale state differs between commerce and catalog")
	require.EqualValues(t, "SOLD_OUT", status())
	require.Equal(t, true, e.scalar(`SELECT sale_stopped_at IS NOT NULL FROM event WHERE id = $1`, id))
	require.EqualValues(t, 1, e.scalar(`SELECT count(*) FROM outbox WHERE key = $1 AND type = 'catalog.event.sale_stopped'`, id))
	require.Equal(t, v+1, e.stateVersion(t, id), "a snapshot for the converged state")
	require.Equal(t, e.stateVersion(t, id), e.scalar(`SELECT version FROM commerce.sale_event WHERE id = $1`, id), "pushed")
	require.EqualValues(t, 1, e.scalar(`SELECT count(*) FROM audit_log WHERE target = $1 AND action = 'CATALOG_EVENT_STOP_SALE'
      AND details->>'reconciledFrom' = 'commerce'`, id))
	require.Empty(t, check().SaleState, "converged")

	// resume: commerce only
	_, err = cmd.ResumeSale(bg, id)
	require.NoError(t, err)
	rep = check()
	require.Equal(t, []string{id}, rep.SaleState)
	require.Empty(t, rep.SaleStateStill)
	require.EqualValues(t, "ON_SALE", status())

	// one show cancelled: commerce only
	_, err = cmd.CancelShow(bg, id, extraShow, false)
	require.NoError(t, err)
	rep = check()
	require.Equal(t, []string{id}, rep.SaleState)
	require.Empty(t, rep.SaleStateStill)
	require.EqualValues(t, "CANCELLED", e.scalar(`SELECT status::text FROM show WHERE id = $1`, extraShow))
	require.EqualValues(t, 1, e.scalar(`SELECT count(*) FROM outbox WHERE key = $1 AND type = 'catalog.show.cancelled'`, id))
	require.EqualValues(t, "ON_SALE", status())

	// catalog ahead (it stopped, commerce never did) is the resume case: commerce decides, catalog resumes
	e.exec(`UPDATE event SET status = 'SOLD_OUT', sale_stopped_at = now() WHERE id = $1`, id)
	rep = check()
	require.Empty(t, rep.SaleStateStill)
	require.EqualValues(t, "ON_SALE", status())

	// event cancelled: commerce only
	shows, err := m.repo.showIDs(bg, id)
	require.NoError(t, err)
	_, err = cmd.CancelEvent(bg, id, shows)
	require.NoError(t, err)
	rep = check()
	require.Equal(t, []string{id}, rep.SaleState)
	require.Empty(t, rep.SaleStateStill)
	require.EqualValues(t, "CANCELLED", status())
	require.EqualValues(t, 1, e.scalar(`SELECT count(*) FROM outbox WHERE key = $1 AND type = 'catalog.event.cancelled'`, id))
	require.Empty(t, check().SaleState, "a cancelled event's shows are not compared")
	require.Zero(t, testutil.ToFloat64(saleStateDrift()))

	// catalog cancelled what commerce did not: never converged automatically (commerce would refund), P1 stays
	other := gaEvent(t, e, "lech-huy")
	e.exec(`UPDATE event SET status = 'CANCELLED', cancelled_at = now(), updated_at = now() - interval '1 minute' WHERE id = $1`, other)
	rep, err = m.CheckDrift(bg)
	require.NoError(t, err)
	require.Equal(t, []string{other}, rep.SaleStateStill)
	require.EqualValues(t, 1, testutil.ToFloat64(saleStateDrift()))
	require.Equal(t, false, e.scalar(`SELECT cancelled FROM commerce.sale_event WHERE id = $1`, other), "commerce untouched")
	require.Contains(t, buf.String(), "sale state not converged")
}

// Final review I6: a venue's name and province are in the snapshot of every event with a show there, and
// commerce's sale_show copies them (order.paid, the tickets and the e-mail read them there). PATCH
// /v1/admin/venues/{id} re-emits the state of each such event that is not ENDED and pushes it: commerce has the
// new venue name and province at once. An ENDED event is left alone; an unchanged PATCH emits nothing.
func TestVenueRenameReachesSaleShow(t *testing.T) {
	e := startSeatEnv(t)
	id := gaEvent(t, e, "doi-ten")
	ended := gaEvent(t, e, "da-xong")
	e.exec(`UPDATE event SET status = 'ENDED' WHERE id = $1`, ended)
	show := e.scalar(`SELECT id::text FROM show WHERE event_id = $1`, id).(string)
	endedShow := e.scalar(`SELECT id::text FROM show WHERE event_id = $1`, ended).(string)
	require.EqualValues(t, "Nhà hát lớn", e.scalar(`SELECT venue_name FROM commerce.sale_show WHERE id = $1`, show))
	require.EqualValues(t, "Hà Nội", e.scalar(`SELECT venue_address FROM commerce.sale_show WHERE id = $1`, show))
	v, vEnded := e.stateVersion(t, id), e.stateVersion(t, ended)

	r := e.api("PATCH", "/v1/admin/venues/"+e.venueID, map[string]any{"name": "Nhà hát Hoà Bình", "provinceCode": "79"})
	require.Equal(t, 200, r.code, r.raw)
	require.Equal(t, "Nhà hát Hoà Bình", r.body["name"])
	require.NotContains(t, r.raw, "propagation")
	require.Equal(t, v+1, e.stateVersion(t, id))
	require.Equal(t, vEnded, e.stateVersion(t, ended), "an ENDED event is not re-emitted")
	last := e.lastState(t, id)
	require.Equal(t, "Nhà hát Hoà Bình", last.GetShows()[0].GetVenueName())
	require.EqualValues(t, "Nhà hát Hoà Bình", e.scalar(`SELECT venue_name FROM commerce.sale_show WHERE id = $1`, show), "pushed: order.paid reads it")
	require.NotEqual(t, "Hà Nội", e.scalar(`SELECT venue_address FROM commerce.sale_show WHERE id = $1`, show), "the new province")
	require.EqualValues(t, "TP. Hồ Chí Minh", e.scalar(`SELECT venue_address FROM commerce.sale_show WHERE id = $1`, show))
	require.EqualValues(t, "79", e.scalar(`SELECT province_code FROM event WHERE id = $1`, id), "the public filter's province")
	require.EqualValues(t, "Nhà hát lớn", e.scalar(`SELECT venue_name FROM commerce.sale_show WHERE id = $1`, endedShow))
	require.EqualValues(t, 1, e.scalar(`SELECT count(*) FROM audit_log WHERE action = 'CATALOG_VENUE_UPDATE' AND target = $1`, e.venueID))

	r = e.api("PATCH", "/v1/admin/venues/"+e.venueID, map[string]any{"name": "Nhà hát Hoà Bình"})
	require.Equal(t, 200, r.code, r.raw)
	require.Equal(t, v+1, e.stateVersion(t, id), "nothing changed: no snapshot")

	require.Equal(t, 400, e.api("PATCH", "/v1/admin/venues/"+e.venueID, map[string]any{"provinceCode": "7"}).code)
	require.Equal(t, 400, e.api("PATCH", "/v1/admin/venues/"+e.venueID, map[string]any{"name": "  "}).code)
	require.Equal(t, 404, e.api("PATCH", "/v1/admin/venues/"+uuidNil, map[string]any{"name": "x"}).code)
}

const uuidNil = "00000000-0000-0000-0000-000000000000"
