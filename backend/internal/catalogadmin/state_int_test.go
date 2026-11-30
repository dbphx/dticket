//go:build int

package catalogadmin

import (
	"context"
	"encoding/json"
	"errors"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/go-chi/chi/v5"
	"github.com/jackc/pgx/v5"
	"github.com/stretchr/testify/require"
	"google.golang.org/grpc"
	"google.golang.org/protobuf/encoding/protojson"
	"google.golang.org/protobuf/proto"

	commercev1 "github.com/dticket/backend/gen/dticket/commerce/v1"
	eventsv1 "github.com/dticket/backend/gen/dticket/events/v1"
	"github.com/dticket/backend/internal/catalog"
	"github.com/dticket/backend/internal/orders/saleproj"
	"github.com/dticket/backend/internal/platform/grpcx"
	"github.com/dticket/backend/internal/platform/kafkax"
	"github.com/dticket/backend/internal/wr/adapters"
)

// stateVersion is the event's state_version.
func (e *env) stateVersion(t *testing.T, id string) int64 {
	t.Helper()
	return e.scalar(`SELECT state_version FROM event WHERE id = $1`, id).(int64)
}

// lastState is the newest catalog.event.state outbox row of the event, decoded.
func (e *env) lastState(t *testing.T, id string) *eventsv1.EventState {
	t.Helper()
	var raw string
	require.NoError(t, e.pool.QueryRow(bg, `SELECT payload::text FROM outbox WHERE type = 'catalog.event.state' AND key = $1
      ORDER BY seq DESC LIMIT 1`, id).Scan(&raw))
	st := &eventsv1.EventState{}
	require.NoError(t, protojson.Unmarshal([]byte(raw), st))
	return st
}

// built is BuildEventState of the event now.
func (e *env) built(t *testing.T, id string) *eventsv1.EventState {
	t.Helper()
	var st *eventsv1.EventState
	require.NoError(t, pgx.BeginFunc(bg, e.pool, func(tx pgx.Tx) error {
		var err error
		st, err = catalog.BuildEventState(bg, tx, id)
		return err
	}))
	return st
}

// Every admin write of an event, its shows or its ticket types bumps state_version by one and writes the
// catalog.event.state snapshot (equal to BuildEventState); stop / resume / cancel also write their fact and
// commerce's sale state first.
func TestEveryAdminWriteEmitsState(t *testing.T) {
	e := startSeatEnv(t)
	now := time.Now()
	var id, showA, showB, ttA, ttB string
	type step struct {
		name string
		do   func() resp
		code int
		fact string
	}
	steps := []step{
		{"create event", func() resp {
			r := e.api("POST", "/v1/admin/events", map[string]any{"slug": "trang-thai", "title": "Đêm trạng thái", "categoryId": e.categoryID,
				"organizerName": "dticket", "saleOpensAt": iso(now.Add(time.Hour)), "coverMediaId": e.readyMedia()})
			if r.code == 201 {
				id = r.body["id"].(string)
			}
			return r
		}, 201, ""},
		{"patch event", func() resp {
			return e.api("PATCH", "/v1/admin/events/"+id, map[string]any{"title": "Đêm trạng thái mới", "holdTtlSeconds": 300})
		}, 200, ""},
		{"slug change", func() resp { return e.api("PATCH", "/v1/admin/events/"+id, map[string]any{"slug": "trang-thai-2"}) }, 200, ""},
		{"create show", func() resp {
			r := e.api("POST", "/v1/admin/events/"+id+"/shows", map[string]any{"venueId": e.venueID, "name": "Suất A",
				"startsAt": iso(now.Add(72 * time.Hour)), "endsAt": iso(now.Add(75 * time.Hour))})
			if r.code == 201 {
				showA = r.body["id"].(string)
			}
			// a second show (not a step of its own: the same route)
			r2 := e.api("POST", "/v1/admin/events/"+id+"/shows", map[string]any{"venueId": e.venueID, "name": "Suất B",
				"startsAt": iso(now.Add(96 * time.Hour)), "endsAt": iso(now.Add(99 * time.Hour))})
			require.Equal(t, 201, r2.code, r2.raw)
			showB = r2.body["id"].(string)
			return r
		}, 201, ""},
		{"patch show", func() resp {
			return e.api("PATCH", "/v1/admin/shows/"+showA, map[string]any{"maxTicketsPerCustomer": 4, "startsAt": iso(now.Add(73 * time.Hour))})
		}, 200, ""},
		{"create ticket type", func() resp {
			r := e.api("POST", "/v1/admin/shows/"+showA+"/ticket-types", map[string]any{"code": "GA", "name": "Vé thường", "price": 300_000,
				"capacity": 100, "saleStartsAt": iso(now), "saleEndsAt": iso(now.Add(70 * time.Hour))})
			if r.code == 201 {
				ttA = r.body["id"].(string)
			}
			r2 := e.api("POST", "/v1/admin/shows/"+showB+"/ticket-types", map[string]any{"code": "GA", "name": "Vé thường", "price": 300_000,
				"capacity": 100, "saleStartsAt": iso(now), "saleEndsAt": iso(now.Add(70 * time.Hour))})
			require.Equal(t, 201, r2.code, r2.raw)
			r3 := e.api("POST", "/v1/admin/shows/"+showA+"/ticket-types", map[string]any{"code": "XOA", "name": "Sẽ xoá", "price": 1,
				"capacity": 1, "saleStartsAt": iso(now), "saleEndsAt": iso(now.Add(70 * time.Hour))})
			require.Equal(t, 201, r3.code, r3.raw)
			ttB = r3.body["id"].(string)
			return r
		}, 201, ""},
		{"patch ticket type", func() resp { return e.api("PATCH", "/v1/admin/ticket-types/"+ttA, map[string]any{"price": 350_000}) }, 200, ""},
		{"delete ticket type", func() resp { return e.api("DELETE", "/v1/admin/ticket-types/"+ttB, nil) }, 204, ""},
		{"publish", func() resp { return e.api("POST", "/v1/admin/events/"+id+"/publish", nil) }, 200, ""},
		{"start sale", func() resp { return e.api("POST", "/v1/admin/events/"+id+"/start-sale", nil) }, 200, ""},
		{"stop sale", func() resp { return e.api("POST", "/v1/admin/events/"+id+"/stop-sale", nil) }, 200, "catalog.event.sale_stopped"},
		{"resume sale", func() resp { return e.api("POST", "/v1/admin/events/"+id+"/resume-sale", nil) }, 200, "catalog.event.sale_resumed"},
		{"cancel show", func() resp {
			return e.api("POST", "/v1/admin/shows/"+showA+"/cancel", map[string]any{"reason": "Nghệ sĩ ốm"})
		}, 200, "catalog.show.cancelled"},
		{"cancel event", func() resp {
			return e.api("POST", "/v1/admin/events/"+id+"/cancel", map[string]any{"reason": "Huỷ"})
		}, 200, "catalog.event.cancelled"},
	}
	require.Len(t, steps, 14)
	var prev int64
	for _, s := range steps {
		facts := int64(0)
		if id != "" && s.fact != "" {
			facts = e.scalar(`SELECT count(*) FROM outbox WHERE key = $1 AND type = $2`, id, s.fact).(int64)
		}
		r := s.do()
		require.Equal(t, s.code, r.code, "%s: %s", s.name, r.raw)
		v := e.stateVersion(t, id)
		want := prev + 1
		if s.name == "create show" || s.name == "create ticket type" { // the step made more than one write
			want = v
			require.Greater(t, v, prev+1, s.name)
		}
		require.Equal(t, want, v, s.name)
		prev = v
		got := e.lastState(t, id)
		require.Equal(t, v, got.GetVersion(), s.name)
		require.True(t, proto.Equal(e.built(t, id), got), "%s: snapshot = BuildEventState\n got %v\nwant %v", s.name, got, e.built(t, id))
		require.EqualValues(t, v, e.scalar(`SELECT count(*) FROM outbox WHERE type = 'catalog.event.state' AND key = $1`, id),
			"%s: one snapshot per write", s.name)
		if s.fact != "" {
			require.EqualValues(t, facts+1, e.scalar(`SELECT count(*) FROM outbox WHERE key = $1 AND type = $2`, id, s.fact), s.name)
		}
		// pushed before the answer: commerce's projection is at this version already, nothing pending
		require.Equal(t, v, e.scalar(`SELECT version FROM commerce.sale_event WHERE id = $1`, id), s.name)
		require.NotContains(t, r.raw, "propagation", s.name)
	}
	last := e.lastState(t, id)
	require.Equal(t, "CANCELLED", last.GetStatus())
	require.Len(t, last.GetShows(), 2)
	require.EqualValues(t, 300, last.GetHoldTtlSeconds())
	require.Equal(t, "trang-thai-2", last.GetSlug())
	require.Equal(t, []string{showA, showB}, []string{last.GetShows()[0].GetShowId(), last.GetShows()[1].GetShowId()}, "ordered by id (v7)")
	require.Equal(t, "CANCELLED", last.GetShows()[0].GetStatus())
	require.EqualValues(t, 4, last.GetShows()[0].GetMaxPerCustomer())
	// commerce applied the sale state commands before catalog's rows changed
	require.Equal(t, true, e.scalar(`SELECT cancelled FROM commerce.sale_event WHERE id = $1`, id))
	require.Equal(t, false, e.scalar(`SELECT sale_stopped FROM commerce.sale_event WHERE id = $1`, id))
	require.EqualValues(t, "CANCELLED", e.scalar(`SELECT status FROM commerce.sale_show WHERE id = $1`, showA))
	require.EqualValues(t, 2, e.scalar(`SELECT count(*) FROM commerce.job WHERE queue = 'orders.cancel_show' AND dedupe_key IN ('cancel:'||$1::text, 'cancel:'||$2::text)`,
		showA, showB))

	// materialize (the show's seat map view box is in the snapshot)
	ev2, show2, _ := seatedShow(t, e, "ghe-ngoi")
	require.Equal(t, 200, e.call("PUT", "/v1/admin/venues/"+e.venueID+"/seatmap", mustJSON(gridMap(1, 2, "A")), staff, "application/json").code)
	v := e.stateVersion(t, ev2)
	r := e.api("POST", "/v1/admin/shows/"+show2+"/seats/materialize", nil)
	require.Equal(t, 200, r.code, r.raw)
	require.Equal(t, v+1, e.stateVersion(t, ev2))
	require.Equal(t, []int32{0, 0, 2000, 1500}, e.lastState(t, ev2).GetShows()[0].GetSeatmapViewBox())
}

// controlStub is a SaleControlService that fails every call with err.
type controlStub struct {
	commercev1.SaleControlServiceClient // GetAppliedVersions: not used by these tests
	err                                 error
	calls                               int
}

func (s *controlStub) ApplyEventState(context.Context, *commercev1.ApplyEventStateRequest, ...grpc.CallOption) (*commercev1.ApplyEventStateResponse, error) {
	s.calls++
	return nil, s.err
}

// The push after the commit fails (commerce UNAVAILABLE): catalog has committed and is the source of truth,
// so the route still answers 200, with details.propagation = "pending"; commerce's projection is behind until
// the Kafka consumer applies the snapshot from the outbox. A route whose body is not an object (204) keeps it.
func TestPushFailureStill200Pending(t *testing.T) {
	e := startSeatEnv(t)
	id := gaEvent(t, e, "day-cham")
	require.Equal(t, 200, e.api("POST", "/v1/admin/events/"+id+"/start-sale", nil).code)
	before := e.scalar(`SELECT version FROM commerce.sale_event WHERE id = $1`, id)
	require.Equal(t, e.stateVersion(t, id), before, "the working push applied start-sale")

	stub := &controlStub{err: grpcx.Error("SERVICE_UNAVAILABLE", nil, 0)}
	rt := chi.NewRouter()
	New(NewRepo(e.pool), adapters.MockStaffAuth{}, slog.New(slog.DiscardHandler)).
		WithSaleState(saleproj.LocalSaleState(e.commerce, slog.New(slog.DiscardHandler))).WithSaleControl(stub).Mount(rt)
	call := func(method, path, body string) *httptest.ResponseRecorder {
		req := httptest.NewRequest(method, path, strings.NewReader(body))
		if body != "" {
			req.Header.Set("Content-Type", "application/json")
		}
		req.Header.Set("X-Dev-Staff", staff)
		rec := httptest.NewRecorder()
		rt.ServeHTTP(rec, req)
		return rec
	}
	rec := call("PATCH", "/v1/admin/events/"+id, `{"title":"Đêm chậm"}`)
	require.Equal(t, 200, rec.Code, rec.Body.String())
	var body map[string]any
	require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &body))
	require.Equal(t, map[string]any{"propagation": "pending"}, body["details"])
	require.Equal(t, "Đêm chậm", body["title"], "the event view is still the answer")
	require.Equal(t, 1, stub.calls)
	require.EqualValues(t, "Đêm chậm", e.scalar(`SELECT title FROM event WHERE id = $1`, id), "catalog committed")
	require.Equal(t, before, e.scalar(`SELECT version FROM commerce.sale_event WHERE id = $1`, id), "commerce is behind")

	// a sale command still goes first (its own service is up), the snapshot push after it fails the same way
	rec = call("POST", "/v1/admin/events/"+id+"/stop-sale", "")
	require.Equal(t, 200, rec.Code, rec.Body.String())
	require.Contains(t, rec.Body.String(), `"propagation":"pending"`)
	require.Equal(t, true, e.scalar(`SELECT sale_stopped FROM commerce.sale_event WHERE id = $1`, id), "the command applied")

	// Kafka later: the consumer gets the newest snapshot of the outbox (as the relay publishes it), the
	// projection catches up
	var raw string
	require.NoError(t, e.pool.QueryRow(bg, `SELECT payload::text FROM outbox WHERE type = 'catalog.event.state' AND key = $1
      ORDER BY seq DESC LIMIT 1`, id).Scan(&raw))
	require.NoError(t, (&saleproj.Projection{Pool: e.commerce}).Handle(bg, kafkax.Record{Key: id, Value: []byte(raw),
		Headers: map[string]string{kafkax.HeaderEventType: catalog.StateEventType}}))
	require.Equal(t, e.stateVersion(t, id), e.scalar(`SELECT version FROM commerce.sale_event WHERE id = $1`, id))
	require.EqualValues(t, "Đêm chậm", e.scalar(`SELECT title FROM commerce.sale_event WHERE id = $1`, id))
}

// saleStub is a SaleStateService that fails every call with err.
type saleStub struct {
	commercev1.SaleStateServiceClient
	err   error
	calls int
}

func (s *saleStub) StopSale(context.Context, *commercev1.StopSaleRequest, ...grpc.CallOption) (*commercev1.StopSaleResponse, error) {
	s.calls++
	return nil, s.err
}

func (s *saleStub) CancelShow(context.Context, *commercev1.CancelShowRequest, ...grpc.CallOption) (*commercev1.CancelShowResponse, error) {
	s.calls++
	return nil, s.err
}

// A failed sale state command: 503, catalog unchanged (no status change, no version, no outbox row).
func TestSaleCommandFailureLeavesCatalogUnchanged(t *testing.T) {
	e := startSeatEnv(t)
	id := gaEvent(t, e, "loi-thuong-mai")
	require.Equal(t, 200, e.api("POST", "/v1/admin/events/"+id+"/start-sale", nil).code)
	showID := e.scalar(`SELECT id::text FROM show WHERE event_id = $1`, id).(string)
	v := e.stateVersion(t, id)
	outboxRows := e.scalar(`SELECT count(*) FROM outbox WHERE key = $1`, id)

	for _, c := range []struct {
		err    error
		code   string
		retry  string
		status int
	}{
		{errors.New("connection refused"), "SERVICE_UNAVAILABLE", "2", 503},
		{grpcx.Error("SERVICE_UNAVAILABLE", nil, 0), "SERVICE_UNAVAILABLE", "2", 503},
		{grpcx.Error("ADMIN_BUSY_RETRY", nil, 0), "ADMIN_BUSY_RETRY", "2", 503},
		{grpcx.Error("INVALID_STATE_TRANSITION", map[string]any{"from": "CANCELLED"}, 0), "INVALID_STATE_TRANSITION", "", 409},
	} {
		stub := &saleStub{err: c.err}
		rt := chi.NewRouter()
		New(NewRepo(e.pool), adapters.MockStaffAuth{}, slog.New(slog.DiscardHandler)).WithSaleState(stub).Mount(rt)
		for _, path := range []string{"/v1/admin/events/" + id + "/stop-sale", "/v1/admin/shows/" + showID + "/cancel"} {
			req := httptest.NewRequest(http.MethodPost, path, nil)
			req.Header.Set("X-Dev-Staff", staff)
			rec := httptest.NewRecorder()
			rt.ServeHTTP(rec, req)
			require.Equal(t, c.status, rec.Code, "%s %v: %s", path, c.err, rec.Body.String())
			require.Contains(t, rec.Body.String(), `"code":"`+c.code+`"`)
			require.Equal(t, c.retry, rec.Header().Get("Retry-After"))
		}
		require.Equal(t, 2, stub.calls)
	}
	// no sale state service at all: 503 too
	rt := chi.NewRouter()
	New(NewRepo(e.pool), adapters.MockStaffAuth{}, slog.New(slog.DiscardHandler)).Mount(rt)
	req := httptest.NewRequest(http.MethodPost, "/v1/admin/events/"+id+"/stop-sale", nil)
	req.Header.Set("X-Dev-Staff", staff)
	rec := httptest.NewRecorder()
	rt.ServeHTTP(rec, req)
	require.Equal(t, 503, rec.Code)

	require.EqualValues(t, "ON_SALE", e.scalar(`SELECT status::text FROM event WHERE id = $1`, id))
	require.EqualValues(t, "SCHEDULED", e.scalar(`SELECT status::text FROM show WHERE id = $1`, showID))
	require.Equal(t, v, e.stateVersion(t, id))
	require.Equal(t, outboxRows, e.scalar(`SELECT count(*) FROM outbox WHERE key = $1`, id))
}

// A crash between commerce's command and catalog's transaction: commerce has the new state, catalog not. The
// admin repeats the action: the command is a no-op success and catalog catches up.
func TestSaleCommandRepeatAfterCrash(t *testing.T) {
	e := startSeatEnv(t)
	id := gaEvent(t, e, "lap-lai")
	require.Equal(t, 200, e.api("POST", "/v1/admin/events/"+id+"/start-sale", nil).code)
	cmd := &saleproj.Commands{Pool: e.commerce}
	changed, err := cmd.StopSale(bg, id) // commerce committed, then catalog's process died
	require.NoError(t, err)
	require.True(t, changed)
	require.EqualValues(t, "ON_SALE", e.scalar(`SELECT status::text FROM event WHERE id = $1`, id))

	r := e.api("POST", "/v1/admin/events/"+id+"/stop-sale", nil)
	require.Equal(t, 200, r.code, r.raw)
	require.Equal(t, "SOLD_OUT", r.body["status"])
	require.Equal(t, true, e.scalar(`SELECT sale_stopped FROM commerce.sale_event WHERE id = $1`, id))

	// the event's only show: its cancel cancels the event, in commerce first
	showID := e.scalar(`SELECT id::text FROM show WHERE event_id = $1`, id).(string)
	r = e.api("POST", "/v1/admin/shows/"+showID+"/cancel", map[string]any{"reason": "Mưa bão"})
	require.Equal(t, 200, r.code, r.raw)
	require.EqualValues(t, "CANCELLED", e.scalar(`SELECT status::text FROM event WHERE id = $1`, id))
	require.Equal(t, true, e.scalar(`SELECT cancelled FROM commerce.sale_event WHERE id = $1`, id))
	require.EqualValues(t, "CANCELLED", e.scalar(`SELECT status FROM commerce.sale_show WHERE id = $1`, showID))
	require.Equal(t, "CANCELLED", e.lastState(t, id).GetStatus())
}
