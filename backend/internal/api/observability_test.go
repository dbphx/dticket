package api_test

import (
	"context"
	"io"
	"log/slog"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/go-chi/chi/v5"
	"github.com/stretchr/testify/require"
	"go.opentelemetry.io/contrib/instrumentation/google.golang.org/grpc/otelgrpc"
	"go.opentelemetry.io/otel/baggage"
	sdktrace "go.opentelemetry.io/otel/sdk/trace"
	"go.opentelemetry.io/otel/sdk/trace/tracetest"
	"go.opentelemetry.io/otel/trace"
	"google.golang.org/grpc"
	grpchealth "google.golang.org/grpc/health"
	healthpb "google.golang.org/grpc/health/grpc_health_v1"

	"github.com/dticket/backend/internal/api"
	"github.com/dticket/backend/internal/inventory"
	"github.com/dticket/backend/internal/payments"
	"github.com/dticket/backend/internal/platform/grpcx"
	"github.com/dticket/backend/internal/platform/tracing"
	"github.com/dticket/backend/internal/ratelimit"
	"github.com/dticket/backend/internal/risk"
)

func quiet() *slog.Logger { return slog.New(slog.NewJSONHandler(io.Discard, nil)) }

// /metrics on the internal listener serves the Prometheus text format with the 5 in-memory counters of
// the domain packages, read at scrape time. The buyer router serves neither /metrics nor /readyz.
func TestMetricsEndpoint(t *testing.T) {
	inventory.CheckViolations.Add(1)
	payments.IPNSignatureInvalid.Add(2)
	payments.ReconcileViolations.Add("R1 refund stuck > 24h", 3)
	risk.EvalDropped.Add(1)
	ratelimit.FailOpen.Add(1)

	in := api.NewInternalServer(nil)
	rec := httptest.NewRecorder()
	in.ServeHTTP(rec, httptest.NewRequest("GET", "/metrics", nil))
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
	rec = httptest.NewRecorder()
	in.ServeHTTP(rec, httptest.NewRequest("GET", "/readyz", nil))
	require.Equal(t, 200, rec.Code)
	require.Equal(t, "ok\n", rec.Body.String())

	// the buyer listener: /healthz unchanged, no /metrics, no /readyz
	h := api.NewServer(api.Deps{Log: quiet()})
	for path, want := range map[string]int{"/healthz": 200, "/metrics": 404, "/readyz": 404} {
		rec = httptest.NewRecorder()
		h.ServeHTTP(rec, httptest.NewRequest("GET", path, nil))
		require.Equal(t, want, rec.Code, path)
	}
	rec = httptest.NewRecorder()
	h.ServeHTTP(rec, httptest.NewRequest("GET", "/healthz", nil))
	require.Equal(t, `{"status":"ok"}`, rec.Body.String())
}

type seen struct {
	sc  atomic.Value // trace.SpanContext
	bag atomic.Value // string
	q   atomic.Value // string: the handler's query (the original request)
	ip  atomic.Value // string: X-Forwarded-For seen by the handler
	cc  *grpc.ClientConn
}

func (s *seen) Mount(r chi.Router) {
	r.Get("/v1/payments/vnpay/return", func(w http.ResponseWriter, r *http.Request) {
		s.sc.Store(trace.SpanContextFromContext(r.Context()))
		s.bag.Store(baggage.FromContext(r.Context()).String())
		s.q.Store(r.URL.RawQuery)
		s.ip.Store(r.Header.Get("X-Forwarded-For"))
		if s.cc != nil {
			ctx, cancel := context.WithTimeout(r.Context(), 2*time.Second)
			defer cancel()
			_, _ = healthpb.NewHealthClient(s.cc).Check(ctx, &healthpb.HealthCheckRequest{})
		}
		w.WriteHeader(204)
	})
}

const (
	clientTrace = "4bf92f3577b34da6a3ce929d0e0e4736"
	clientSpan  = "00f067aa0ba902b7"
	signedQuery = "vnp_Amount=100000&vnp_SecureHash=deadbeefcafe&vnp_TxnRef=o-1"
)

func edgeRequest(h http.Handler) {
	r := httptest.NewRequest("GET", "/v1/payments/vnpay/return?"+signedQuery, nil)
	r.Header.Set("traceparent", "00-"+clientTrace+"-"+clientSpan+"-01") // sampled
	r.Header.Set("baggage", "tenant=evil,role=admin")
	r.Header.Set("X-Forwarded-For", "203.0.113.9")
	r.RemoteAddr = "198.51.100.4:5555"
	h.ServeHTTP(httptest.NewRecorder(), r)
}

// At the public edge a client's traceparent (even sampled) never becomes the parent: the server span is a
// new root linking to it; client baggage is dropped; exported span attributes carry neither the query
// string nor the client address. The handler still gets the original request. The edge span's context
// propagates to outgoing gRPC (the internal propagator).
func TestTraceparentPropagated(t *testing.T) {
	// tracing disabled: the middleware is a no-op, the client's context is not adopted
	tracing.Disable()
	s := &seen{}
	edgeRequest(api.NewServer(api.Deps{Log: quiet(), Payments: s}))
	require.False(t, s.sc.Load().(trace.SpanContext).IsValid(), "no client trace adopted")
	require.Empty(t, s.bag.Load())
	require.Equal(t, signedQuery, s.q.Load())

	exp := tracetest.NewInMemoryExporter()
	tp := sdktrace.NewTracerProvider(sdktrace.WithSyncer(exp))
	tracing.Use(tp)
	t.Cleanup(func() { _ = tp.Shutdown(context.Background()); tracing.Disable() })

	// a gRPC callee that records the trace id it sees
	var calleeTrace atomic.Value
	gs := grpc.NewServer(
		grpc.StatsHandler(otelgrpc.NewServerHandler(otelgrpc.WithPropagators(tracing.Propagator()))),
		grpc.UnaryInterceptor(func(ctx context.Context, req any, _ *grpc.UnaryServerInfo, h grpc.UnaryHandler) (any, error) {
			calleeTrace.Store(trace.SpanContextFromContext(ctx).TraceID().String())
			return h(ctx, req)
		}))
	healthpb.RegisterHealthServer(gs, grpchealth.NewServer())
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	require.NoError(t, err)
	go func() { _ = gs.Serve(ln) }()
	defer gs.Stop()
	cc, err := grpcx.Dial(context.Background(), ln.Addr().String(), grpcx.ClientOptions{Caller: "api"})
	require.NoError(t, err)
	defer cc.Close()

	s = &seen{cc: cc}
	edgeRequest(api.NewServer(api.Deps{Log: quiet(), Payments: s}))
	sc := s.sc.Load().(trace.SpanContext)
	require.True(t, sc.IsValid())
	require.NotEqual(t, clientTrace, sc.TraceID().String(), "the client's trace is not the parent")
	require.Empty(t, s.bag.Load(), "client baggage dropped")
	require.Equal(t, signedQuery, s.q.Load(), "the handler gets the original query")
	require.Equal(t, "203.0.113.9", s.ip.Load(), "and the original headers")
	require.Equal(t, sc.TraceID().String(), calleeTrace.Load(), "the edge span propagates over gRPC")

	var server sdktrace.ReadOnlySpan
	for _, sp := range exp.GetSpans().Snapshots() {
		if sp.SpanKind() == trace.SpanKindServer && strings.HasPrefix(sp.Name(), "HTTP ") {
			server = sp
		}
	}
	require.NotNil(t, server)
	require.False(t, server.Parent().IsValid(), "a new root")
	require.Len(t, server.Links(), 1)
	require.Equal(t, clientTrace, server.Links()[0].SpanContext.TraceID().String(), "the client's context is only a link")
	for _, sp := range exp.GetSpans().Snapshots() {
		for _, kv := range sp.Attributes() {
			v := kv.Value.Emit()
			require.NotContains(t, v, "vnp_", "%s=%s", kv.Key, v)
			require.NotContains(t, v, "deadbeef", "%s=%s", kv.Key, v)
			require.NotContains(t, v, "203.0.113.9", "%s=%s", kv.Key, v)
			require.NotContains(t, v, "198.51.100.4", "%s=%s", kv.Key, v)
			require.NotEqual(t, "url.query", string(kv.Key))
			require.NotEqual(t, "client.address", string(kv.Key))
		}
	}

	// probes are not traced
	exp.Reset()
	api.NewServer(api.Deps{Log: quiet()}).ServeHTTP(httptest.NewRecorder(), httptest.NewRequest("GET", "/healthz", nil))
	require.Empty(t, exp.GetSpans())
}
