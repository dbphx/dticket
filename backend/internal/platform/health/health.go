// Package health is a process's liveness and readiness: HTTP /healthz (the process answers), /readyz
// (every dependency check passes) and the same readiness on grpc.health.v1.
package health

import (
	"context"
	"encoding/json"
	"net/http"
	"sync"
	"time"

	"google.golang.org/grpc"

	"github.com/dticket/backend/internal/platform/grpcx"
)

// DefaultTimeout bounds a check that sets no Timeout.
const DefaultTimeout = time.Second

// Check is one readiness dependency (postgres, redis, ...).
type Check struct {
	Name    string
	Timeout time.Duration // 0 = DefaultTimeout
	Fn      func(ctx context.Context) error
}

// Ping is a Check named name with the default timeout.
func Ping(name string, fn func(ctx context.Context) error) Check {
	return Check{Name: name, Fn: fn}
}

// Registry runs the checks.
type Registry struct {
	checks []Check
}

// New returns a registry of checks.
func New(checks ...Check) *Registry {
	return &Registry{checks: checks}
}

// Results runs every check concurrently, each under its own timeout: name → nil or its error.
func (r *Registry) Results(ctx context.Context) map[string]error {
	out := make(map[string]error, len(r.checks))
	var mu sync.Mutex
	var wg sync.WaitGroup
	for _, c := range r.checks {
		wg.Add(1)
		go func(c Check) {
			defer wg.Done()
			t := c.Timeout
			if t <= 0 {
				t = DefaultTimeout
			}
			cctx, cancel := context.WithTimeout(ctx, t)
			defer cancel()
			err := c.Fn(cctx)
			mu.Lock()
			out[c.Name] = err
			mu.Unlock()
		}(c)
	}
	wg.Wait()
	return out
}

// Ready is nil when every check passes, else the first failure found.
func (r *Registry) Ready(ctx context.Context) error {
	for _, err := range r.Results(ctx) {
		if err != nil {
			return err
		}
	}
	return nil
}

// Liveness answers 200 {"status":"ok"} (no dependency: a live process that cannot reach PG is unready,
// not dead).
func (r *Registry) Liveness() http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"status":"ok"}`))
	})
}

// Readiness answers 200 {"status":"ready","checks":{name:"ok"}} when every check passes, else 503
// {"status":"unready","checks":{name:"ok"|error text}}. Internal port only (never routed by the gateway).
func (r *Registry) Readiness() http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		res := r.Results(req.Context())
		checks := make(map[string]string, len(res))
		code, state := http.StatusOK, "ready"
		for name, err := range res {
			if err != nil {
				checks[name] = err.Error()
				code, state = http.StatusServiceUnavailable, "unready"
			} else {
				checks[name] = "ok"
			}
		}
		w.Header().Set("Content-Type", "application/json")
		w.Header().Set("Cache-Control", "no-store")
		w.WriteHeader(code)
		_ = json.NewEncoder(w).Encode(map[string]any{"status": state, "checks": checks})
	})
}

// GRPC makes grpc.health.v1 Check("") of s (a grpcx.NewServer server) answer this readiness.
func (r *Registry) GRPC(s *grpc.Server) {
	grpcx.SetReadiness(s, r.Ready)
}
