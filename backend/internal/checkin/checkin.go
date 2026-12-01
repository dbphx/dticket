// Package checkin is ticketing's gate check-in (spec 03 §4): the gates of a show, the gate devices (enroll
// with a one-time code, then a device token plus a device-held ECDSA P-256 key signing every request) and,
// from Task 6, sync and scans. It owns ticketing.checkin_gate and ticketing.checkin_device and is served by
// cmd/ticketing (internal/tickets/http mounts Module). Staff routes (/v1/admin/shows/{id}/checkin/*,
// /v1/admin/checkin/*) use adapters.StaffAuth and write ticketing.audit_log; device routes (/v1/checkin/*)
// use DeviceAuth but POST /v1/checkin/enroll, which takes the enroll code.
//
// A show id is any uuid staff give: ticketing does not ask catalog whether it exists (a show with no ticket
// yet can have gates and devices).
package checkin

import (
	"encoding/json"
	"errors"
	"io"
	"log/slog"
	"net/http"
	"time"

	"github.com/go-chi/chi/v5"
	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/dticket/backend/internal/api"
	"github.com/dticket/backend/internal/wr/adapters"
)

// Module mounts the check-in routes.
type Module struct {
	pool  *pgxpool.Pool
	staff adapters.StaffAuth
	auth  *DeviceAuth
	log   *slog.Logger
}

// New: pool is ticketing's (search_path ticketing); staff authenticates the /v1/admin routes.
func New(pool *pgxpool.Pool, staff adapters.StaffAuth, log *slog.Logger) *Module {
	if log == nil {
		log = slog.Default()
	}
	return &Module{pool: pool, staff: staff, auth: NewDeviceAuth(pool, log), log: log}
}

func (m *Module) Mount(r chi.Router) {
	m.mountAdmin(r)
	m.mountDevice(r)
}

// apiErr is a contract error a handler returns.
type apiErr struct {
	status  int
	code    string
	message string
	details map[string]any
}

func (e *apiErr) Error() string { return e.code }

func invalid(details map[string]any) *apiErr {
	return &apiErr{http.StatusBadRequest, "VALIDATION_FAILED", "The request is invalid.", details}
}

var errNotFound = &apiErr{http.StatusNotFound, "NOT_FOUND", "Not found.", nil}

func (m *Module) render(w http.ResponseWriter, r *http.Request, err error) {
	var ae *apiErr
	if errors.As(err, &ae) {
		var details any // a nil map would render null; the contract wants {}
		if ae.details != nil {
			details = ae.details
		}
		api.RenderError(w, ae.status, ae.code, ae.message, details)
		return
	}
	m.log.Error("checkin: request failed", "method", r.Method, "path", r.URL.Path, "err", err.Error())
	api.RenderError(w, http.StatusInternalServerError, "INTERNAL", "Internal error.", nil)
}

// writeJSON answers status with v, never cached (device configuration, enroll codes and tokens).
func writeJSON(w http.ResponseWriter, status int, v any) {
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	w.Header().Set("Cache-Control", "no-store")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(v)
}

// readJSON decodes the body (≤ 64 KiB) into v; an empty body is {}.
func readJSON(r *http.Request, v any) error {
	b, err := io.ReadAll(io.LimitReader(r.Body, 64<<10+1))
	if err != nil || len(b) > 64<<10 {
		return invalid(map[string]any{"body": "too large or unreadable"})
	}
	if len(b) == 0 {
		return nil
	}
	if err := json.Unmarshal(b, v); err != nil {
		return invalid(map[string]any{"body": "not valid JSON for this request"})
	}
	return nil
}

func pathUUID(r *http.Request, name string) (uuid.UUID, error) {
	id, err := uuid.Parse(chi.URLParam(r, name))
	if err != nil {
		return uuid.Nil, invalid(map[string]any{name: "must be a uuid"})
	}
	return id, nil
}

// audit writes one ticketing.audit_log row in tx.
func audit(r *http.Request, tx pgx.Tx, actor uuid.UUID, action, target string, details map[string]any) error {
	if details == nil {
		details = map[string]any{}
	}
	_, err := tx.Exec(r.Context(), `INSERT INTO audit_log (id, actor, action, target, details) VALUES ($1, $2, $3, $4, $5)`,
		uuid.Must(uuid.NewV7()), actor, action, target, details)
	return err
}

func isUnique(err error, constraint string) bool {
	var pe *pgconn.PgError
	return errors.As(err, &pe) && pe.Code == "23505" && pe.ConstraintName == constraint
}

func utc(t *time.Time) *time.Time {
	if t == nil {
		return nil
	}
	u := t.UTC()
	return &u
}
