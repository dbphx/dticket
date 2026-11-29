package api_test

import (
	"context"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/go-chi/chi/v5"
	"github.com/stretchr/testify/require"
	sdktrace "go.opentelemetry.io/otel/sdk/trace"
	"go.opentelemetry.io/otel/sdk/trace/tracetest"
	"go.opentelemetry.io/otel/trace"

	"github.com/dticket/backend/internal/api"
	"github.com/dticket/backend/internal/inventory"
	"github.com/dticket/backend/internal/payments"
	"github.com/dticket/backend/internal/platform/tracing"
	"github.com/dticket/backend/internal/ratelimit"
	"github.com/dticket/backend/internal/risk"
)

func quiet() *slog.Logger { return slog.New(slog.NewJSONHandler(io.Discard, nil)) }

// /metrics serves the Prometheus text format with the 5 in-memory counters of the domain packages,
// read at scrape time.
func TestMetricsEndpoint(t *testing.T) {
	inventory.CheckViolations.Add(1)
	payments.IPNSignatureInvalid.Add(2)
	payments.ReconcileViolations.Add("R1 refund stuck > 24h", 3)
	risk.EvalDropped.Add(1)
	ratelimit.FailOpen.Add(1)

	h := api.NewServer(api.Deps{Log: quiet()})
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, httptest.NewRequest("GET", "/metrics", nil))
	require.Equal(t, 200, rec.Code)
	require.Contains(t, rec.Header().Get("Content-Type"), "text/plain")
	body := rec.Body.String()
	for _, name := range []string{"dticket_inventory_check_violations_total", "dticket_reconcile_violations_total",
		"dticket_ipn_signature_invalid_total", "dticket_risk_eval_dropped_total", "dticket_ratelimit_fail_open_total"} {
		require.Contains(t, body, "# TYPE "+name+" counter", name)
	}
	require.Contains(t, body, `dticket_reconcile_violations_total{check="R1 refund stuck > 24h"} 3`)
	require.Regexp(t, `(?m)^dticket_ipn_signature_invalid_total [1-9]`, body)
	require.Contains(t, body, "go_goroutines", "runtime metrics too")

	// /readyz without checks is ready; /healthz unchanged
	rec = httptest.NewRecorder()
	h.ServeHTTP(rec, httptest.NewRequest("GET", "/readyz", nil))
	require.Equal(t, 200, rec.Code)
	rec = httptest.NewRecorder()
	h.ServeHTTP(rec, httptest.NewRequest("GET", "/healthz", nil))
	require.Equal(t, 200, rec.Code)
	require.Equal(t, `{"status":"ok"}`, rec.Body.String())
}

type traceMod struct{ seen *atomic.Value }

func (m traceMod) Mount(r chi.Router) {
	r.Get("/v1/trace", func(w http.ResponseWriter, r *http.Request) {
		m.seen.Store(trace.SpanContextFromContext(r.Context()))
		w.WriteHeader(204)
	})
}

const (
	parentTrace = "4bf92f3577b34da6a3ce929d0e0e4736"
	parentSpan  = "00f067aa0ba902b7"
	traceparent = "00-" + parentTrace + "-" + parentSpan + "-01"
)

// An incoming traceparent reaches the handler's context (and from there every outgoing call): without
// an OTLP endpoint by propagation only, with tracing enabled as the parent of the request's server span.
func TestTraceparentPropagated(t *testing.T) {
	var seen atomic.Value
	req := func(h http.Handler, path string) {
		r := httptest.NewRequest("GET", path, nil)
		r.Header.Set("traceparent", traceparent)
		h.ServeHTTP(httptest.NewRecorder(), r)
	}

	// no OTLP endpoint: propagation only
	tracing.Disable()
	require.False(t, tracing.Enabled())
	h := api.NewServer(api.Deps{Log: quiet(), Orders: traceMod{&seen}})
	req(h, "/v1/trace")
	sc := seen.Load().(trace.SpanContext)
	require.Equal(t, parentTrace, sc.TraceID().String())
	require.Equal(t, parentSpan, sc.SpanID().String())
	require.True(t, sc.IsRemote())

	// tracing enabled: a server span, child of the incoming traceparent
	exp := tracetest.NewInMemoryExporter()
	tp := sdktrace.NewTracerProvider(sdktrace.WithSyncer(exp))
	tracing.Use(tp)
	t.Cleanup(func() { _ = tp.Shutdown(context.Background()); tracing.Disable() })
	h = api.NewServer(api.Deps{Log: quiet(), Orders: traceMod{&seen}})
	req(h, "/v1/trace")
	sc = seen.Load().(trace.SpanContext)
	require.Equal(t, parentTrace, sc.TraceID().String())
	require.NotEqual(t, parentSpan, sc.SpanID().String(), "the handler runs in the server span")
	spans := exp.GetSpans()
	require.Len(t, spans, 1)
	require.Equal(t, parentTrace, spans[0].SpanContext.TraceID().String())
	require.Equal(t, parentSpan, spans[0].Parent.SpanID().String())
	require.True(t, strings.HasPrefix(spans[0].Name, "HTTP GET"))

	// probes and scrapes are not traced
	exp.Reset()
	req(h, "/healthz")
	req(h, "/metrics")
	require.Empty(t, exp.GetSpans())
}
