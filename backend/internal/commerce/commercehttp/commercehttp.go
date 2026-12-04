// Package commercehttp is the commerce router's own HTTP routes that moved off catalog (plan services-split
// Task 11): the public seat map of a show (GET /v1/shows/{id}/seats, read from commerce's show_seat /
// show_section and its sale rows) and the checkout risk-flag backoffice (/v1/admin/risk-flags*, staff auth).
// The gateway routes ~ ^/v1/shows/[^/]+/seats$ and :8081 /v1/admin/risk-flags to commerce. sales.go adds the
// read-only sales reconciliation report (/v1/admin/sales*, staff auth, :8081 → commerce).
package commercehttp

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"log/slog"
	"mime"
	"net/http"
	"regexp"
	"strings"
	"unicode/utf8"

	"github.com/go-chi/chi/v5"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/dticket/backend/internal/api"
	"github.com/dticket/backend/internal/pgerr"
	"github.com/dticket/backend/internal/platform"
	"github.com/dticket/backend/internal/risk"
	"github.com/dticket/backend/internal/wr/adapters"
)

var uuidRe = regexp.MustCompile(`(?i)^[0-9a-f]{8}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{12}$`)

// Module mounts the routes (api.Module).
type Module struct {
	pool  *pgxpool.Pool
	staff adapters.StaffAuth
	risk  *risk.Service // nil: no /v1/admin/risk-flags routes
	log   *slog.Logger
	// salesExportMax: the row cap of /v1/admin/sales/export.csv; 0 = SalesExportMaxRows (tests lower it)
	salesExportMax int
	// salesExportRow: a test seam, called for every row of an export before it is written (nil in production)
	salesExportRow func(n int) error
	// salesExports: the exports this process builds at once (SalesExportConcurrency slots, never waited for)
	salesExports chan struct{}
}

var _ api.Module = (*Module)(nil)

// New is the module on commerce's pool; staff authenticates the backoffice routes.
func New(pool *pgxpool.Pool, staff adapters.StaffAuth, log *slog.Logger) *Module {
	if log == nil {
		log = slog.Default()
	}
	return &Module{pool: pool, staff: staff, log: log, salesExports: make(chan struct{}, SalesExportConcurrency)}
}

// WithRisk enables the risk-flag routes.
func (m *Module) WithRisk(s *risk.Service) *Module {
	m.risk = s
	return m
}

// Mount implements api.Module.
func (m *Module) Mount(r chi.Router) {
	r.Get("/v1/shows/{id}/seats", m.seats)
	r.Get("/v1/admin/sales", m.staffRoute(false, m.listSales))
	r.Get("/v1/admin/sales/summary", m.staffRoute(false, m.salesSummary))
	r.Get("/v1/admin/sales/export.csv", m.exportSales)
	if m.risk != nil {
		r.Get("/v1/admin/risk-flags", m.staffRoute(false, m.listRiskFlags))
		r.Post("/v1/admin/risk-flags/{id}/dismiss", m.staffRoute(true, m.dismissRiskFlag))
		r.Post("/v1/admin/risk-flags/{id}/action", m.staffRoute(true, m.actionRiskFlag))
	}
}

// ---------- public seat map ----------

// SeatSection is one section drawn on the public seat map.
type SeatSection struct {
	ID       string  `json:"id"`
	Code     *string `json:"code"`
	Name     string  `json:"name"`
	Geometry *string `json:"geometry"`
	Color    *string `json:"color"`
	Zone     bool    `json:"zone"` // an area sold by quantity (its ticket type has zoneCode = code); no seats
}

// PublicSeat is one seat of a show. Status is available | unavailable: held, sold and blocked all read as
// unavailable (01 §2.5: the public never learns which).
type PublicSeat struct {
	ID           string   `json:"id"`
	SectionID    string   `json:"sectionId"`
	Row          string   `json:"row"`
	Number       string   `json:"number"`
	X            *float64 `json:"x"`
	Y            *float64 `json:"y"`
	TicketTypeID *string  `json:"ticketTypeId"`
	Status       string   `json:"status"`
}

// SeatMapView is GET /v1/shows/{id}/seats.
type SeatMapView struct {
	ViewBox  []int         `json:"viewBox"`
	Sections []SeatSection `json:"sections"`
	Seats    []PublicSeat  `json:"seats"`
}

var errShowNotFound = errors.New("show not found")

// ShowSeats returns the show's materialized seats with the sections they are in, all from the show's own
// snapshot (show_seat, show_section, and the view box of commerce's sale_show row; 01 §2.3): a later seat map
// import does not change it. A show of a draft event (or one commerce has not seen) is not found.
func ShowSeats(ctx context.Context, pool *pgxpool.Pool, showID string) (*SeatMapView, error) {
	v := SeatMapView{Sections: []SeatSection{}, Seats: []PublicSeat{}}
	err := pool.QueryRow(ctx, `SELECT ss.seatmap_view_box FROM sale_show ss JOIN sale_event se ON se.id = ss.event_id
    WHERE ss.id = $1 AND se.status IS NOT NULL AND se.status <> 'DRAFT'`, showID).Scan(&v.ViewBox)
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, errShowNotFound
	}
	if err != nil {
		return nil, err
	}
	rows, err := pool.Query(ctx, `SELECT section_id::text, code, name, geometry, color, is_zone FROM show_section
    WHERE show_id = $1 ORDER BY sort_order, code`, showID)
	if err != nil {
		return nil, err
	}
	v.Sections, err = pgx.CollectRows(rows, func(row pgx.CollectableRow) (SeatSection, error) {
		var s SeatSection
		return s, row.Scan(&s.ID, &s.Code, &s.Name, &s.Geometry, &s.Color, &s.Zone)
	})
	if err != nil {
		return nil, err
	}
	rows, err = pool.Query(ctx, `SELECT id::text, section_id::text, row_label, seat_number, x::float8, y::float8,
      ticket_type_id::text, CASE WHEN status = 'available' THEN 'available' ELSE 'unavailable' END
    FROM show_seat WHERE show_id = $1 ORDER BY idx`, showID)
	if err != nil {
		return nil, err
	}
	v.Seats, err = pgx.CollectRows(rows, func(row pgx.CollectableRow) (PublicSeat, error) {
		var s PublicSeat
		return s, row.Scan(&s.ID, &s.SectionID, &s.Row, &s.Number, &s.X, &s.Y, &s.TicketTypeID, &s.Status)
	})
	if err != nil {
		return nil, err
	}
	return &v, nil
}

// seats is the public seat map of a show: geometry and seat state together, cached 2 s at the edge (the hold
// itself decides; a seat just taken answers SEAT_UNAVAILABLE and the client reloads, 01 §2.5).
func (m *Module) seats(w http.ResponseWriter, r *http.Request) {
	id := chi.URLParam(r, "id")
	if !uuidRe.MatchString(id) {
		showNotFound(w)
		return
	}
	v, err := ShowSeats(r.Context(), m.pool, strings.ToLower(id))
	if errors.Is(err, errShowNotFound) {
		showNotFound(w)
		return
	}
	if err != nil && r.Context().Err() == nil && pgerr.Unavailable(err) {
		m.log.Warn("seat map query: database unavailable", "err", err.Error())
		api.RenderUnavailable(w)
		return
	}
	if err != nil {
		m.log.Error("seat map query failed", "err", err.Error())
		api.RenderError(w, http.StatusInternalServerError, "INTERNAL", "Internal error.", nil)
		return
	}
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	w.Header().Set("Cache-Control", "public, max-age=2")
	_ = json.NewEncoder(w).Encode(v)
}

func showNotFound(w http.ResponseWriter) {
	api.RenderError(w, http.StatusNotFound, "SHOW_NOT_FOUND", "Show not found.", nil)
}

// ---------- staff routes ----------

// httpErr is a rendered error.
type httpErr struct {
	status  int
	code    string
	msg     string
	details any
}

func (e *httpErr) Error() string { return e.code }

func fail(status int, code, msg string, details any) *httpErr {
	return &httpErr{status: status, code: code, msg: msg, details: details}
}

type staffHandler func(ctx context.Context, r *http.Request, staff string, body map[string]any) (int, any, error)

// staffRoute wraps a backoffice handler as catalog's admin routes do: staff auth (401), application/json
// only for writes (415), a JSON object body (400), no-store.
func (m *Module) staffRoute(write bool, h staffHandler) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		staff, err := m.staff.Verify(r.Context(), r.Header)
		if err != nil {
			api.RenderError(w, http.StatusUnauthorized, "UNAUTHENTICATED", "Staff authentication required.", nil)
			return
		}
		body := map[string]any{}
		if write {
			b, herr := readBody(r)
			if herr != nil {
				m.render(w, herr)
				return
			}
			if b != nil {
				body = b
			}
		}
		status, v, err := h(r.Context(), r, staff, body)
		if err != nil {
			m.render(w, err)
			return
		}
		w.Header().Set("Cache-Control", "no-store")
		w.Header().Set("Content-Type", "application/json; charset=utf-8")
		w.WriteHeader(status)
		_ = json.NewEncoder(w).Encode(v)
	}
}

// readBody: nil for an empty body; a JSON object otherwise; anything not application/json is 415.
func readBody(r *http.Request) (map[string]any, *httpErr) {
	ct := r.Header.Get("Content-Type")
	if ct == "" && r.ContentLength == 0 {
		return nil, nil
	}
	if mt, _, err := mime.ParseMediaType(ct); err != nil || mt != "application/json" {
		return nil, fail(415, "UNSUPPORTED_MEDIA_TYPE", "Admin writes take application/json.", nil)
	}
	raw, err := io.ReadAll(io.LimitReader(r.Body, 256<<10))
	if err != nil {
		return nil, fail(400, "VALIDATION_FAILED", "Unreadable body.", nil)
	}
	if strings.TrimSpace(string(raw)) == "" {
		return nil, nil
	}
	var m map[string]any
	if err := json.Unmarshal(raw, &m); err != nil {
		return nil, fail(400, "VALIDATION_FAILED", "The body must be a JSON object.", nil)
	}
	return m, nil
}

func (m *Module) render(w http.ResponseWriter, err error) {
	var he *httpErr
	if errors.As(err, &he) {
		api.RenderError(w, he.status, he.code, he.msg, he.details)
		return
	}
	m.log.Error("commerce admin failed", "err", err.Error())
	api.RenderError(w, 500, "INTERNAL", "Internal error.", nil)
}

func invalid(issues ...string) *httpErr {
	return fail(400, "VALIDATION_FAILED", "Invalid request.", map[string]any{"issues": issues})
}

// ---------- checkout risk flags (07 §8.1) ----------
//
// Rules only flag; staff dismiss (a human, the flag stops counting toward the hold block) or act (block the
// customer through identity's CustomerAdminService). Paid orders are never touched here.
//
//	GET  /v1/admin/risk-flags?showId=&status=   newest first (≤ 500), each with its (customer, show) score
//	POST /v1/admin/risk-flags/{id}/dismiss      {reason?}  OPEN → DISMISSED (audited)
//	POST /v1/admin/risk-flags/{id}/action       {reason?}  block the customer, OPEN → ACTIONED (audited)

var errFlagNotFound = fail(404, "RISK_FLAG_NOT_FOUND", "Risk flag not found.", nil)

func (m *Module) listRiskFlags(ctx context.Context, r *http.Request, _ string, _ map[string]any) (int, any, error) {
	q := r.URL.Query()
	show, status := q.Get("showId"), q.Get("status")
	if show != "" && !uuidRe.MatchString(show) {
		return 0, nil, invalid("showId: invalid format")
	}
	switch status {
	case "", risk.StatusOpen, risk.StatusDismissed, risk.StatusActioned:
	default:
		return 0, nil, invalid("status: must be OPEN, DISMISSED or ACTIONED")
	}
	items, err := m.risk.List(ctx, show, status)
	if err != nil {
		return 0, nil, err
	}
	return http.StatusOK, map[string]any{"items": items, "blockScore": m.risk.BlockScore()}, nil
}

// flagDecision reads {reason?} (plain text, ≤ 500 characters) and the flag id.
func flagDecision(r *http.Request, body map[string]any) (id, reason string, err error) {
	id = chi.URLParam(r, "id")
	if !uuidRe.MatchString(id) {
		return "", "", errFlagNotFound
	}
	var issues []string
	for k := range body {
		if k != "reason" {
			issues = append(issues, k+": unknown field")
		}
	}
	if v, ok := body["reason"]; ok && v != nil {
		s, isStr := v.(string)
		switch {
		case !isStr:
			issues = append(issues, "reason: must be a string")
		case !platform.ValidText(s):
			issues = append(issues, "reason: must not contain U+0000 or invalid UTF-8")
		case utf8.RuneCountInString(s) > 500:
			issues = append(issues, "reason: length must be 0..500")
		case !platform.PlainText(s):
			issues = append(issues, "reason: must be plain text")
		default:
			reason = s
		}
	}
	if len(issues) > 0 {
		return "", "", invalid(issues...)
	}
	return id, reason, nil
}

func (m *Module) riskErr(err error) error {
	switch {
	case errors.Is(err, risk.ErrNotFound):
		return errFlagNotFound
	case errors.Is(err, risk.ErrNotOpen):
		return fail(409, "RISK_FLAG_NOT_OPEN", "This flag was already decided.", nil)
	case errors.Is(err, risk.ErrCustomerGone):
		return fail(409, "CUSTOMER_NOT_FOUND", "The customer no longer exists.", nil)
	case errors.Is(err, risk.ErrIdentityUnavailable):
		m.log.Warn("risk flag action: identity unavailable", "err", err.Error())
		return fail(503, "SERVICE_UNAVAILABLE", "Temporarily unavailable, try again shortly.", nil)
	}
	return err
}

func (m *Module) dismissRiskFlag(ctx context.Context, r *http.Request, staff string, body map[string]any) (int, any, error) {
	id, reason, err := flagDecision(r, body)
	if err != nil {
		return 0, nil, err
	}
	v, err := m.risk.Dismiss(ctx, id, staff, reason)
	if err != nil {
		return 0, nil, m.riskErr(err)
	}
	return http.StatusOK, v, nil
}

func (m *Module) actionRiskFlag(ctx context.Context, r *http.Request, staff string, body map[string]any) (int, any, error) {
	id, reason, err := flagDecision(r, body)
	if err != nil {
		return 0, nil, err
	}
	v, err := m.risk.Action(ctx, id, staff, reason)
	if err != nil {
		return 0, nil, m.riskErr(err)
	}
	return http.StatusOK, v, nil
}
