// Package tracing sets up OpenTelemetry tracing for a dticket process. Spans are exported over OTLP/gRPC
// only when OTEL_EXPORTER_OTLP_ENDPOINT (or OTEL_EXPORTER_OTLP_TRACES_ENDPOINT) is set; otherwise the
// tracer provider stays the no-op one and only the W3C traceparent is propagated: an incoming
// traceparent reaches the request context (and from there outgoing gRPC calls and Kafka headers), at the
// cost of one header parse per request.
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
	enabled    atomic.Bool
)

func init() { otel.SetTextMapPropagator(propagator) }

// Propagator is the W3C trace-context + baggage propagator every process uses.
func Propagator() propagation.TextMapPropagator { return propagator }

// Enabled reports whether spans are recorded and exported (Init found an OTLP endpoint, or Use set a
// provider).
func Enabled() bool { return enabled.Load() }

// Init installs the global tracer provider of service: an OTLP/gRPC exporter with a batch span processor
// when OTEL_EXPORTER_OTLP_ENDPOINT / OTEL_EXPORTER_OTLP_TRACES_ENDPOINT is set (the exporter and the
// sampler read the standard OTEL_* variables), else nothing (no-op provider, propagation only). shutdown
// flushes and stops the exporter; it is a no-op without one.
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

// skipPaths are probe and scrape routes: never traced.
var skipPaths = map[string]bool{"/healthz": true, "/readyz": true, "/metrics": true}

// HTTPMiddleware traces each request of service. With tracing enabled it is otelhttp (a server span,
// child of the incoming traceparent). Without, it only extracts the incoming traceparent into the request
// context, so the trace still propagates downstream and the hot path pays no span bookkeeping. The choice
// is made when the middleware is built (after Init).
func HTTPMiddleware(service string) func(http.Handler) http.Handler {
	if Enabled() {
		return otelhttp.NewMiddleware(service,
			otelhttp.WithPropagators(propagator),
			otelhttp.WithFilter(func(r *http.Request) bool { return !skipPaths[r.URL.Path] }),
			otelhttp.WithSpanNameFormatter(func(_ string, r *http.Request) string { return "HTTP " + r.Method }),
		)
	}
	return func(next http.Handler) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if r.Header.Get("traceparent") != "" {
				r = r.WithContext(propagator.Extract(r.Context(), propagation.HeaderCarrier(r.Header)))
			}
			next.ServeHTTP(w, r)
		})
	}
}
