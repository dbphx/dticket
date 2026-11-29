// Package tracing sets up OpenTelemetry tracing for a dticket process. Spans are exported over OTLP/gRPC
// only when OTEL_EXPORTER_OTLP_ENDPOINT (or OTEL_EXPORTER_OTLP_TRACES_ENDPOINT) is set; otherwise the
// tracer provider stays the no-op one.
//
// Trust: the public HTTP listeners (api, queue-http) are an edge. A client's traceparent never becomes the
// parent of our spans there (it is only a link) and client baggage is dropped (HTTPMiddleware). Between
// services (gRPC, Kafka headers) the full trace-context + baggage propagator applies (Propagator).
package tracing

import (
	"context"
	"net/http"
	"os"
	"strings"
	"sync/atomic"

	"go.opentelemetry.io/contrib/instrumentation/net/http/otelhttp"
	"go.opentelemetry.io/otel"
	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/exporters/otlp/otlptrace/otlptracegrpc"
	"go.opentelemetry.io/otel/propagation"
	"go.opentelemetry.io/otel/sdk/resource"
	sdktrace "go.opentelemetry.io/otel/sdk/trace"
	"go.opentelemetry.io/otel/trace"
	"go.opentelemetry.io/otel/trace/noop"
)

var (
	propagator = propagation.NewCompositeTextMapPropagator(propagation.TraceContext{}, propagation.Baggage{})
	// edgePropagator reads only traceparent / tracestate from a client (as a link): no client baggage
	edgePropagator propagation.TextMapPropagator = propagation.TraceContext{}
	enabled        atomic.Bool
)

func init() { otel.SetTextMapPropagator(propagator) }

// Propagator is the W3C trace-context + baggage propagator between dticket services (gRPC, Kafka).
func Propagator() propagation.TextMapPropagator { return propagator }

// Enabled reports whether spans are recorded and exported (Init found an OTLP endpoint, or Use set a
// provider).
func Enabled() bool { return enabled.Load() }

// Init installs the global tracer provider of service: an OTLP/gRPC exporter with a batch span processor
// when OTEL_EXPORTER_OTLP_ENDPOINT / OTEL_EXPORTER_OTLP_TRACES_ENDPOINT is set (the exporter and the
// sampler read the standard OTEL_* variables), else nothing (no-op provider). shutdown flushes and stops
// the exporter; it is a no-op without one.
func Init(ctx context.Context, service string) (shutdown func(context.Context) error, err error) {
	if strings.TrimSpace(os.Getenv("OTEL_EXPORTER_OTLP_ENDPOINT")) == "" &&
		strings.TrimSpace(os.Getenv("OTEL_EXPORTER_OTLP_TRACES_ENDPOINT")) == "" {
		return func(context.Context) error { return nil }, nil
	}
	exp, err := otlptracegrpc.New(ctx)
	if err != nil {
		return nil, err
	}
	res, err := resource.Merge(resource.Default(), resource.NewSchemaless(attribute.String("service.name", service)))
	if err != nil {
		res = resource.Default()
	}
	tp := sdktrace.NewTracerProvider(sdktrace.WithBatcher(exp), sdktrace.WithResource(res))
	Use(tp)
	return tp.Shutdown, nil
}

// Use installs tp as the global tracer provider and marks tracing enabled (Init, tests).
func Use(tp trace.TracerProvider) {
	otel.SetTracerProvider(tp)
	enabled.Store(true)
}

// Disable puts the no-op provider back (tests).
func Disable() {
	otel.SetTracerProvider(noop.NewTracerProvider())
	enabled.Store(false)
}

// skipPaths are probe routes: never traced.
var skipPaths = map[string]bool{"/healthz": true, "/readyz": true, "/metrics": true}

type origReqKey struct{}

// HTTPMiddleware traces the requests of a public listener (service: api, queue-http). The choice is made
// when the middleware is built (after Init):
//   - tracing disabled: next as it is (no work on the hot path);
//   - enabled: an otelhttp server span that is a new root: the client's traceparent (W3C trace context
//     only, no baggage) is kept as a link, never as the parent, so a client can neither force sampling
//     nor join our traces. The span sees a redacted copy of the request: no query string (the payment
//     return / IPN queries carry signed gateway data), no client address (RemoteAddr, X-Forwarded-For,
//     Forwarded, X-Real-IP). The handler gets the original request.
func HTTPMiddleware(service string) func(http.Handler) http.Handler {
	if !Enabled() {
		return func(next http.Handler) http.Handler { return next }
	}
	return func(next http.Handler) http.Handler {
		restore := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			orig, _ := r.Context().Value(origReqKey{}).(*http.Request)
			if orig == nil {
				next.ServeHTTP(w, r)
				return
			}
			o := orig.WithContext(r.Context())
			o.Body = r.Body // otelhttp's body wrapper (request size)
			next.ServeHTTP(w, o)
		})
		traced := otelhttp.NewHandler(restore, service,
			otelhttp.WithPropagators(edgePropagator),
			otelhttp.WithPublicEndpointFn(func(*http.Request) bool { return true }),
			otelhttp.WithFilter(func(r *http.Request) bool { return !skipPaths[r.URL.Path] }),
			otelhttp.WithSpanNameFormatter(func(_ string, r *http.Request) string { return "HTTP " + r.Method }),
		)
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if skipPaths[r.URL.Path] {
				next.ServeHTTP(w, r)
				return
			}
			red := r.Clone(context.WithValue(r.Context(), origReqKey{}, r))
			red.URL.RawQuery, red.URL.ForceQuery = "", false
			red.RequestURI = red.URL.Path
			red.RemoteAddr = ""
			for _, h := range []string{"X-Forwarded-For", "Forwarded", "X-Real-Ip"} {
				red.Header.Del(h)
			}
			traced.ServeHTTP(w, red)
		})
	}
}
