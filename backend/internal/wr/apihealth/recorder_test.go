package apihealth

import (
	"context"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
)

type clock struct{ t time.Time }

func (c *clock) now() time.Time      { return c.t }
func (c *clock) add(d time.Duration) { c.t = c.t.Add(d) }
func newClock() *clock               { return &clock{t: time.UnixMilli(1_800_000_000_000)} }
func ms(n int) time.Duration         { return time.Duration(n) * time.Millisecond }
func record(r *Recorder, status, n, latencyMs int) {
	for range n {
		r.Record(status, ms(latencyMs))
	}
}

func TestRecorderWindow(t *testing.T) {
	c := newClock()
	r := NewRecorder(c.now)
	require.Equal(t, Sample{}, r.Snapshot())

	record(r, 201, 97, 20)
	record(r, 500, 2, 20)
	record(r, 503, 1, 20)
	s := r.Snapshot()
	require.EqualValues(t, 100, s.Total)
	require.EqualValues(t, 3, s.Err5xx)
	require.InDelta(t, 3.0, s.Api5xxPct(), 1e-9)
	require.LessOrEqual(t, s.P95Ms, 25.0)

	// 4xx is the buyer's answer, not a checkout failure
	record(r, 409, 50, 20)
	require.EqualValues(t, 3, r.Snapshot().Err5xx)

	// the window is 60 s: samples older than that drop out
	c.add(59 * time.Second)
	require.EqualValues(t, 150, r.Snapshot().Total)
	c.add(2 * time.Second)
	require.Equal(t, Sample{}, r.Snapshot())
}

func TestRecorderP95(t *testing.T) {
	c := newClock()
	r := NewRecorder(c.now)
	record(r, 201, 94, 30)
	record(r, 201, 6, 900)
	s := r.Snapshot()
	require.Greater(t, s.P95Ms, 500.0, "6 % of holds above 900 ms: p95 is slow")

	r2 := NewRecorder(c.now)
	record(r2, 201, 96, 30)
	record(r2, 201, 4, 900)
	require.LessOrEqual(t, r2.Snapshot().P95Ms, 500.0, "4 % slow: p95 still fast")

	// a slow second in the past still counts while it is inside the window
	c.add(30 * time.Second)
	require.Greater(t, r.Snapshot().P95Ms, 500.0)
}

func TestMiddlewareRecordsStatusAndPanics(t *testing.T) {
	c := newClock()
	r := NewRecorder(c.now)
	ok := r.Middleware(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(201) }))
	implicit := r.Middleware(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { _, _ = w.Write([]byte("x")) }))
	fail := r.Middleware(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(502) }))
	boom := r.Middleware(http.HandlerFunc(func(http.ResponseWriter, *http.Request) { panic("boom") }))
	for _, h := range []http.Handler{ok, implicit, fail} {
		h.ServeHTTP(httptest.NewRecorder(), httptest.NewRequest("POST", "/v1/me/orders", nil))
	}
	require.Panics(t, func() {
		boom.ServeHTTP(httptest.NewRecorder(), httptest.NewRequest("POST", "/v1/me/orders", nil))
	})
	s := r.Snapshot()
	require.EqualValues(t, 4, s.Total)
	require.EqualValues(t, 2, s.Err5xx, "502 and the panic (recovered as 500 upstream)")
}

// GO-API-124 F1: which order-route answers are checkout faults.

func serve(h http.Handler, ctx context.Context) {
	req := httptest.NewRequest("POST", "/v1/me/orders", nil)
	if ctx != nil {
		req = req.WithContext(ctx)
	}
	h.ServeHTTP(httptest.NewRecorder(), req)
}

func answer(status int, code string) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(status)
		_, _ = w.Write([]byte(`{"error":{"code":"` + code + `","message":"x","details":{}}}`))
	})
}

func TestMiddlewareIgnoresClientGone(t *testing.T) {
	c := newClock()
	r := NewRecorder(c.now)
	ctx, cancel := context.WithCancel(context.Background())
	cancel() // the buyer hung up: whatever the handler answers is not a checkout fault
	serve(r.Middleware(answer(500, "INTERNAL")), ctx)
	serve(r.Middleware(answer(503, "SERVICE_UNAVAILABLE")), ctx)
	require.Equal(t, Sample{}, r.Snapshot())
}

func TestMiddlewareCountsServerTimeout(t *testing.T) {
	// a deadline set by the server (not the client) is a slow checkout: it counts
	c := newClock()
	r := NewRecorder(c.now)
	ctx, cancel := context.WithDeadline(context.Background(), time.Now().Add(-time.Second))
	defer cancel()
	serve(r.Middleware(answer(500, "INTERNAL")), ctx)
	require.EqualValues(t, 1, r.Snapshot().Err5xx)
}

func TestMiddlewareClassifies5xx(t *testing.T) {
	c := newClock()
	r := NewRecorder(c.now)
	// designed back pressure: answered, not a fault
	serve(r.Middleware(answer(503, "INVENTORY_BUSY")), nil)
	s := r.Snapshot()
	require.EqualValues(t, 1, s.Total)
	require.EqualValues(t, 0, s.Err5xx, "INVENTORY_BUSY is the sale lock's back pressure")
	// the database cannot serve, an internal error, a bad gateway: faults
	serve(r.Middleware(answer(503, "SERVICE_UNAVAILABLE")), nil)
	serve(r.Middleware(answer(500, "INTERNAL")), nil)
	serve(r.Middleware(answer(502, "BAD_GATEWAY")), nil)
	s = r.Snapshot()
	require.EqualValues(t, 4, s.Total)
	require.EqualValues(t, 3, s.Err5xx)
}

func TestMiddlewareAttributesTheOrdersQueue(t *testing.T) {
	c := newClock()
	r := NewRecorder(c.now)
	qidOf := func(req *http.Request) string { return req.Header.Get("X-Qid") }
	h := r.MiddlewareFor(answer(500, "INTERNAL"), qidOf)
	req := httptest.NewRequest("POST", "/v1/me/orders", nil)
	req.Header.Set("X-Qid", "evA")
	h.ServeHTTP(httptest.NewRecorder(), req)
	serve(h, nil) // no queue (ungated order): main
	require.EqualValues(t, 1, r.SnapshotFor("evA").Err5xx)
	require.EqualValues(t, 1, r.SnapshotFor("main").Err5xx)
	require.EqualValues(t, 0, r.SnapshotFor("evB").Total)
	require.ElementsMatch(t, []string{"main", "evA"}, r.Queues())
}

// Review round 1, item 5: a request the client gave up on after hanging longer than HangAfter is a fault (a hung
// checkout must still brake); a quick hang-up stays ignored.
func TestMiddlewareCountsLongHangsEvenWhenCanceled(t *testing.T) {
	c := newClock()
	r := NewRecorder(c.now)
	slow := func(d time.Duration) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
			time.Sleep(d)
			w.WriteHeader(503)
		})
	}
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	r.hangAfter = 50 * time.Millisecond // HangAfter is 2 s; shortened so the test runs fast
	serve(r.Middleware(slow(80*time.Millisecond)), ctx)
	require.EqualValues(t, 1, r.Snapshot().Err5xx, "hung past HangAfter, then canceled: a fault")
	serve(r.Middleware(slow(0)), ctx)
	s := r.Snapshot()
	require.EqualValues(t, 1, s.Total, "a quick hang-up is not recorded")
	require.Equal(t, 2*time.Second, HangAfter)
}
