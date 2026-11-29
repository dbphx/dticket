// Package admin is the notification service's backoffice API: the ticket e-mails (emails.go), moved from
// catalogadmin (plan services-split Task 6). The gateway routes /v1/admin/emails* on the backoffice listener
// (:8081) to the notification service; the api mounts the same module only in NOTIFICATION_MODE=inprocess
// (the rollback).
//
// Staff auth is the backoffice's (adapters.StaffAuth: mock X-Dev-Staff only in dev, real = 401 until spec 04);
// writes take application/json (415) and no fields; every resend writes an audit_log row of the notification
// schema with the staff id. The order's status comes from commerce (OrderSource), never from a join.
package admin

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"log/slog"
	"mime"
	"net/http"
	"regexp"
	"sort"
	"strings"
	"time"

	"github.com/go-chi/chi/v5"
	"github.com/jackc/pgx/v5/pgxpool"
	"google.golang.org/grpc/status"

	"github.com/dticket/backend/internal/api"
	"github.com/dticket/backend/internal/wr/adapters"
)

// OrderSource is the order's current status and event as commerce has it: commerce.v1.OrderQueryService in
// the notification service (notification.CommerceOrders), commerce.PGOrders inside the api. Errors are gRPC
// status errors in the dticket contract (grpcx.Error: ORDER_NOT_FOUND …; UNAVAILABLE / DEADLINE_EXCEEDED when
// commerce cannot answer → 503 SERVICE_UNAVAILABLE).
type OrderSource interface {
	OrderStatus(ctx context.Context, orderID string) (status, eventID string, err error)
}

// Module is the e-mail routes on pool (search_path notification: email_message, job, audit_log).
type Module struct {
	pool   *pgxpool.Pool
	staff  adapters.StaffAuth
	orders OrderSource
	log    *slog.Logger
	now    func() time.Time
}

var _ api.Module = (*Module)(nil)

// New builds the module.
func New(pool *pgxpool.Pool, staff adapters.StaffAuth, orders OrderSource, log *slog.Logger) *Module {
	if log == nil {
		log = slog.Default()
	}
	return &Module{pool: pool, staff: staff, orders: orders, log: log, now: time.Now}
}

// Mount registers the routes.
func (m *Module) Mount(r chi.Router) {
	r.Get("/v1/admin/emails", m.route(false, m.listEmails))
	r.Get("/v1/admin/emails/{id}", m.route(false, m.getEmail))
	r.Post("/v1/admin/emails/{id}/resend", m.route(true, m.resendEmail))
}

var uuidRe = regexp.MustCompile(`(?i)^[0-9a-f]{8}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{12}$`)

// apiErr is a rendered error.
type apiErr struct {
	status  int
	code    string
	msg     string
	details any
}

func (e *apiErr) Error() string { return e.code }

func fail(status int, code, msg string, details any) *apiErr {
	return &apiErr{status: status, code: code, msg: msg, details: details}
}

type handler func(ctx context.Context, r *http.Request, staff string, body map[string]any) (int, any, error)

// route wraps a handler: staff auth, the JSON body of a write (an object, or none), error rendering.
func (m *Module) route(write bool, h handler) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		staff, err := m.staff.Verify(r.Context(), r.Header)
		if err != nil {
			api.RenderError(w, http.StatusUnauthorized, "UNAUTHENTICATED", "Staff authentication required.", nil)
			return
		}
		var body map[string]any
		if write {
			if body, err = readBody(r); err != nil {
				m.render(w, err)
				return
			}
		}
		st, v, err := h(r.Context(), r, staff, body)
		if err != nil {
			m.render(w, err)
			return
		}
		w.Header().Set("Cache-Control", "no-store")
		w.Header().Set("Content-Type", "application/json; charset=utf-8")
		w.WriteHeader(st)
		_ = json.NewEncoder(w).Encode(v)
	}
}

// readBody: nil for an empty body; a JSON object otherwise; anything not application/json is 415.
func readBody(r *http.Request) (map[string]any, error) {
	ct := r.Header.Get("Content-Type")
	if ct == "" && r.ContentLength == 0 {
		return nil, nil
	}
	if mt, _, err := mime.ParseMediaType(ct); err != nil || mt != "application/json" {
		return nil, fail(415, "UNSUPPORTED_MEDIA_TYPE", "Admin writes take application/json.", nil)
	}
	raw, err := io.ReadAll(io.LimitReader(r.Body, 64<<10))
	if err != nil {
		return nil, fail(400, "VALIDATION_FAILED", "Unreadable body.", nil)
	}
	if strings.TrimSpace(string(raw)) == "" {
		return nil, nil
	}
	var b map[string]any
	if err := json.Unmarshal(raw, &b); err != nil {
		return nil, fail(400, "VALIDATION_FAILED", "The body must be a JSON object.", nil)
	}
	return b, nil
}

// noFields refuses any key of body (a write that takes none).
func noFields(body map[string]any) error {
	if len(body) == 0 {
		return nil
	}
	issues := make([]string, 0, len(body))
	for k := range body {
		issues = append(issues, k+": unknown field")
	}
	sort.Strings(issues)
	return fail(400, "VALIDATION_FAILED", "Invalid request.", map[string]any{"issues": issues})
}

func (m *Module) render(w http.ResponseWriter, err error) {
	var ae *apiErr
	if errors.As(err, &ae) {
		api.RenderError(w, ae.status, ae.code, ae.msg, ae.details)
		return
	}
	if _, ok := status.FromError(err); ok { // commerce's answer (or its absence), in the public contract
		api.RenderGRPCError(w, err)
		return
	}
	m.log.Error("notification admin failed", "err", err.Error())
	api.RenderError(w, 500, "INTERNAL", "Internal error.", nil)
}

func pathID(r *http.Request, notFound *apiErr) (string, error) {
	id := chi.URLParam(r, "id")
	if !uuidRe.MatchString(id) {
		return "", notFound
	}
	return strings.ToLower(id), nil
}
