package api

import (
	"encoding/json"
	"fmt"
	"log/slog"
	"net/http"
	"runtime/debug"
	"time"

	"github.com/go-chi/chi/v5"
	"github.com/go-chi/chi/v5/middleware"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/redis/go-redis/v9"

	"github.com/dticket/backend/internal/platform/grpcx"
	"github.com/dticket/backend/internal/platform/health"
	"github.com/dticket/backend/internal/platform/metrics"
	"github.com/dticket/backend/internal/platform/tracing"
)

// Module is a feature area that registers its routes on the router (guard, identity, catalog, orders).
type Module interface {
	Mount(r chi.Router)
}

// Deps are the server's collaborators. Each later task fills one Module field (nil = not mounted).
type Deps struct {
	Pool  *pgxpool.Pool
	Redis *redis.Client
	Log   *slog.Logger

	Guard    Module
	Identity Module
	Catalog  Module
	Orders   Module
	// Payments: attempts, gateway IPN / return, the mock pay page (internal/payments).
	Payments Module
	// Admin is the staff catalog API (internal/catalogadmin): events, shows, ticket types.
	Admin Module

	// Ready answers /readyz (health.Registry.Readiness: PG, Redis); nil = always ready.
	Ready http.Handler
}

// NewServer returns the api router: /healthz (liveness, unchanged), /readyz, /metrics (Prometheus text;
// the gateway never routes either: internal port only), trace propagation (tracing.HTTPMiddleware),
// request logging, the JSON error renderer for 404/405, and the mounted modules.
func NewServer(d Deps) http.Handler {
	log := d.Log
	if log == nil {
		log = slog.Default()
	}
	r := chi.NewRouter()
	r.Use(tracing.HTTPMiddleware("api"), middleware.RequestID, requestLog(log), recoverer(log))
	r.NotFound(func(w http.ResponseWriter, _ *http.Request) {
		RenderError(w, http.StatusNotFound, "NOT_FOUND", "not found", nil)
	})
	r.MethodNotAllowed(func(w http.ResponseWriter, _ *http.Request) {
		RenderError(w, http.StatusMethodNotAllowed, "METHOD_NOT_ALLOWED", "method not allowed", nil)
	})
	r.Get("/healthz", func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"status":"ok"}`))
	})
	ready := d.Ready
	if ready == nil {
		ready = health.New().Readiness()
	}
	r.Method(http.MethodGet, "/readyz", ready)
	r.Method(http.MethodGet, "/metrics", metrics.Handler())
	for _, m := range []Module{d.Guard, d.Identity, d.Catalog, d.Orders, d.Payments, d.Admin} {
		if m != nil {
			m.Mount(r)
		}
	}
	return r
}

// RenderError writes the contract error body {"error":{"code","message","details"}}; nil details = {}.
func RenderError(w http.ResponseWriter, status int, code, message string, details any) {
	if details == nil {
		details = map[string]any{}
	}
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(map[string]any{"error": map[string]any{"code": code, "message": message, "details": details}})
}

// RenderGRPCError writes the contract error body of a failed gRPC call (grpcx.HTTPError: the callee's
// reason, status and details; Retry-After from its RetryInfo).
func RenderGRPCError(w http.ResponseWriter, err error) {
	st, code, msg, details, retry := grpcx.HTTPError(err)
	if retry > 0 {
		w.Header().Set("Retry-After", grpcx.RetryAfterSeconds(retry))
	}
	var d any
	if details != nil {
		d = details
	}
	RenderError(w, st, code, msg, d)
}

func requestLog(log *slog.Logger) func(http.Handler) http.Handler {
	return func(next http.Handler) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			ww := middleware.NewWrapResponseWriter(w, r.ProtoMajor)
			start := time.Now()
			next.ServeHTTP(ww, r)
			status := ww.Status()
			if status == 0 {
				status = http.StatusOK
			}
			log.Info("request", "method", r.Method, "path", r.URL.Path, "status", status,
				"bytes", ww.BytesWritten(), "ms", time.Since(start).Milliseconds(), "request_id", middleware.GetReqID(r.Context()))
		})
	}
}

// recoverer replaces chi's plain-text middleware.Recoverer: a panic is logged through slog (with the
// stack) and answered with the JSON error contract, 500 INTERNAL, unless the response has already
// started (then it is only logged). http.ErrAbortHandler is re-panicked
// (net/http's way of aborting a response on purpose).
func recoverer(log *slog.Logger) func(http.Handler) http.Handler {
	return func(next http.Handler) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			ww := middleware.NewWrapResponseWriter(w, r.ProtoMajor)
			defer func() {
				rec := recover()
				if rec == nil {
					return
				}
				if rec == http.ErrAbortHandler {
					panic(rec)
				}
				log.Error("panic", "err", fmt.Sprint(rec), "method", r.Method, "path", r.URL.Path,
					"request_id", middleware.GetReqID(r.Context()), "stack", string(debug.Stack()))
				// once the response has started, writing again would corrupt it: log only
				if ww.Status() == 0 && r.Header.Get("Connection") != "Upgrade" {
					RenderError(ww, http.StatusInternalServerError, "INTERNAL", "Internal error.", nil)
				}
			}()
			next.ServeHTTP(ww, r)
		})
	}
}
