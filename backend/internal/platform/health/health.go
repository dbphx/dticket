// Package health is a process's liveness and readiness: HTTP /healthz (the process answers), /readyz
// (every fatal dependency check passes) and the same readiness on grpc.health.v1. Probe routes live on
// the process's internal listener, never on the buyer listener.
package health

import (
	"context"
	"log/slog"
	"net/http"
	"sort"
	"strings"
	"sync"
	"time"

	"google.golang.org/grpc"

	"github.com/dticket/backend/internal/platform/grpcx"
	"github.com/dticket/backend/internal/platform/metrics"
)

// DefaultTimeout bounds a check that sets no Timeout.
const DefaultTimeout = time.Second

// FailThreshold is how many consecutive failures of a fatal check make the process not ready
// (hysteresis: one slow ping does not pull a pod out of rotation). One success resets the count.
const FailThreshold = 3

// Check is one readiness dependency (postgres, redis, ...).
type Check struct {
	Name    string
	Timeout time.Duration // 0 = DefaultTimeout
	Fn      func(ctx context.Context) error
	// Optional: a failure is logged, never makes the process not ready (a dependency the process
	// degrades without, e.g. Redis for the api: rate limits fail open, the guard has its own rules).
	Optional bool
}

// Ping is a fatal Check named name with the default timeout.
func Ping(name string, fn func(ctx context.Context) error) Check {
	return Check{Name: name, Fn: fn}
}

// Optional is a non-fatal Check named name with the default timeout.
func Optional(name string, fn func(ctx context.Context) error) Check {
	return Check{Name: name, Fn: fn, Optional: true}
}

// Registry runs the checks and keeps each one's consecutive failure count.
type Registry struct {
	checks []Check
	log    *slog.Logger
	mu     sync.Mutex
	fails  map[string]int
}

// New returns a registry of checks.
func New(checks ...Check) *Registry {
	return &Registry{checks: checks, log: slog.Default(), fails: map[string]int{}}
}

// WithLog sets the logger of check failures (default slog.Default()).
func (r *Registry) WithLog(l *slog.Logger) *Registry {
	if l != nil {
		r.log = l
	}
	return r
}

// Evaluate runs every check concurrently, each under its own timeout, logs the failures, and returns
// the names (sorted) of the fatal checks that have now failed FailThreshold times in a row: empty = ready.
func (r *Registry) Evaluate(ctx context.Context) []string {
	errs := make([]error, len(r.checks))
	var wg sync.WaitGroup
	for i, c := range r.checks {
		wg.Add(1)
		go func(i int, c Check) {
			defer wg.Done()
			t := c.Timeout
			if t <= 0 {
				t = DefaultTimeout
			}
			cctx, cancel := context.WithTimeout(ctx, t)
			defer cancel()
			errs[i] = c.Fn(cctx)
		}(i, c)
	}
	wg.Wait()
	r.mu.Lock()
	defer r.mu.Unlock()
	var failing []string
	for i, c := range r.checks {
		if errs[i] == nil {
			if r.fails[c.Name] > 0 {
				r.log.Info("readiness check recovered", "check", c.Name)
			}
			r.fails[c.Name] = 0
			continue
		}
		r.fails[c.Name]++
		n := r.fails[c.Name]
		r.log.Warn("readiness check failed", "check", c.Name, "optional", c.Optional, "consecutive", n, "err", errs[i].Error())
		if !c.Optional && n >= FailThreshold {
			failing = append(failing, c.Name)
		}
	}
	sort.Strings(failing)
	return failing
}

// Ready is nil when the process is ready (Evaluate is empty), else an error naming the failing checks.
func (r *Registry) Ready(ctx context.Context) error {
	if failing := r.Evaluate(ctx); len(failing) > 0 {
		return &notReady{failing}
	}
	return nil
}

type notReady struct{ checks []string }

func (e *notReady) Error() string { return "fail " + strings.Join(e.checks, ",") }

// Liveness answers 200 {"status":"ok"} (no dependency: a live process that cannot reach PG is unready,
// not dead).
func (r *Registry) Liveness() http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"status":"ok"}`))
	})
}

// Readiness answers 200 "ok", or 503 "fail <check>[,<check>]" naming the fatal checks past
// FailThreshold. No error text in the body (it is logged).
func (r *Registry) Readiness() http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		w.Header().Set("Content-Type", "text/plain; charset=utf-8")
		w.Header().Set("Cache-Control", "no-store")
		if err := r.Ready(req.Context()); err != nil {
			w.WriteHeader(http.StatusServiceUnavailable)
			_, _ = w.Write([]byte(err.Error() + "\n"))
			return
		}
		_, _ = w.Write([]byte("ok\n"))
	})
}

// GRPC makes grpc.health.v1 Check("") and Watch("") of s (a grpcx.NewServer server) follow this
// readiness.
func (r *Registry) GRPC(s *grpc.Server) {
	grpcx.SetReadiness(s, r.Ready)
}

// InternalHandler is the handler of a process's internal listener (never published or routed by the
// gateway): GET /healthz (liveness), /readyz (r's readiness; nil = always ready) and /metrics.
func InternalHandler(r *Registry) http.Handler {
	if r == nil {
		r = New()
	}
	mux := http.NewServeMux()
	mux.Handle("GET /healthz", r.Liveness())
	mux.Handle("GET /readyz", r.Readiness())
	mux.Handle("GET /metrics", metrics.Handler())
	return mux
}
