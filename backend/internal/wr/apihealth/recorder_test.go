package apihealth

import (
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
