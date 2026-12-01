package tickethttp

import (
	"encoding/json"
	"errors"
	"log/slog"
	"net/http"
	"time"

	"github.com/go-chi/chi/v5"
	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/dticket/backend/internal/api"
)

// UpcomingWindow: a show stays "upcoming" until this long after its start (the buyer still needs the QR at
// the gate of a show that has begun).
const UpcomingWindow = 6 * time.Hour

// me is the buyer's "Vé của tôi": the tickets the caller owns (owner_customer_id), VOID ones included without
// their QR, with the display fields of their order's snapshot (ticketing reads nothing of catalog or commerce).
type me struct {
	pool *pgxpool.Pool
	auth *api.BuyerAuth
	log  *slog.Logger
}

func (m *me) Mount(r chi.Router) {
	r.With(m.auth.Middleware).Get("/v1/me/tickets", m.list)
	r.With(m.auth.Middleware).Get("/v1/me/tickets/{id}", m.one)
}

type ticket struct {
	ID             string     `json:"id"`
	Code           string     `json:"code"`
	Status         string     `json:"status"`
	TicketTypeName string     `json:"ticketTypeName"`
	SeatLabel      *string    `json:"seatLabel,omitempty"`
	ZoneCode       *string    `json:"zoneCode,omitempty"`
	QR             *string    `json:"qr,omitempty"`
	CheckedInAt    *time.Time `json:"checkedInAt,omitempty"`
	VoidReason     *string    `json:"voidReason,omitempty"`
}

type show struct {
	ShowID       string     `json:"showId"`
	EventID      string     `json:"eventId"`
	EventTitle   string     `json:"eventTitle"`
	ShowName     string     `json:"showName"`
	StartsAt     *time.Time `json:"startsAt"` // null when the order's snapshot is gone (a legacy ticket)
	VenueName    string     `json:"venueName"`
	VenueAddress string     `json:"venueAddress"`
}

// row is one ticket with its show.
type row struct {
	ticket
	show
}

// selectTickets reads the caller's tickets with their snapshot's display fields; the caller appends WHERE
// conditions on t / starts_at and the ORDER BY.
const selectTickets = `SELECT t.id::text, t.code, t.status, coalesce(t.ticket_type_name, ''), t.seat_label, t.zone_code,
       CASE WHEN t.status = 'VOID' THEN NULL ELSE t.qr_payload END, t.checked_in_at, t.void_reason,
       t.show_id::text, t.event_id::text, coalesce(p.payload->>'eventTitle', ''), coalesce(p.payload->>'showName', ''),
       (p.payload->>'showStartsAt')::timestamptz, coalesce(p.payload->>'venueName', ''), coalesce(p.payload->>'venueAddress', '')
  FROM ticket t LEFT JOIN order_snapshot p ON p.order_id = t.order_id
 WHERE t.owner_customer_id = $1`

func scanRow(r pgx.CollectableRow) (row, error) {
	var x row
	err := r.Scan(&x.ID, &x.Code, &x.Status, &x.TicketTypeName, &x.SeatLabel, &x.ZoneCode, &x.QR, &x.CheckedInAt, &x.VoidReason,
		&x.ShowID, &x.EventID, &x.EventTitle, &x.ShowName, &x.StartsAt, &x.VenueName, &x.VenueAddress)
	if x.CheckedInAt != nil {
		*x.CheckedInAt = x.CheckedInAt.UTC()
	}
	if x.StartsAt != nil {
		*x.StartsAt = x.StartsAt.UTC()
	}
	return x, err
}

// list: GET /v1/me/tickets?upcoming=true|false. upcoming (default): shows starting after now − UpcomingWindow
// (or of unknown start), soonest first; false: the others, latest first. Tickets within a show by issue order.
func (m *me) list(w http.ResponseWriter, r *http.Request) {
	upcoming := true
	switch r.URL.Query().Get("upcoming") {
	case "", "true":
	case "false":
		upcoming = false
	default:
		api.RenderError(w, http.StatusBadRequest, "VALIDATION_FAILED", "upcoming must be true or false.",
			map[string]any{"upcoming": "true | false"})
		return
	}
	cid, err := uuid.Parse(api.CustomerID(r.Context()))
	if err != nil { // a token whose sub is not a customer id owns no ticket
		writeJSON(w, map[string]any{"shows": []any{}})
		return
	}
	q := selectTickets + ` AND ((p.payload->>'showStartsAt')::timestamptz IS NULL
         OR (p.payload->>'showStartsAt')::timestamptz >= now() - make_interval(secs => $2))
       ORDER BY 14 ASC NULLS LAST, 10, 1`
	if !upcoming {
		q = selectTickets + ` AND (p.payload->>'showStartsAt')::timestamptz < now() - make_interval(secs => $2)
       ORDER BY 14 DESC, 10, 1`
	}
	rows, err := m.pool.Query(r.Context(), q, cid, UpcomingWindow.Seconds())
	var all []row
	if err == nil {
		all, err = pgx.CollectRows(rows, scanRow)
	}
	if err != nil {
		m.fail(w, r, err)
		return
	}
	type group struct {
		show
		Tickets []ticket `json:"tickets"`
	}
	shows := []*group{}
	at := map[string]*group{}
	for _, x := range all {
		g := at[x.ShowID]
		if g == nil {
			g = &group{show: x.show, Tickets: []ticket{}}
			at[x.ShowID] = g
			shows = append(shows, g)
		}
		g.Tickets = append(g.Tickets, x.ticket)
	}
	writeJSON(w, map[string]any{"shows": shows})
}

// one: GET /v1/me/tickets/{id}, the ticket and its show. Not the caller's (or not a ticket id): 404
// TICKET_NOT_FOUND, never 403 (whether a ticket id exists is not told).
func (m *me) one(w http.ResponseWriter, r *http.Request) {
	id, err1 := uuid.Parse(chi.URLParam(r, "id"))
	cid, err2 := uuid.Parse(api.CustomerID(r.Context()))
	if err1 != nil || err2 != nil {
		api.RenderError(w, http.StatusNotFound, "TICKET_NOT_FOUND", "Ticket not found.", nil)
		return
	}
	rows, err := m.pool.Query(r.Context(), selectTickets+` AND t.id = $2`, cid, id)
	var x row
	if err == nil {
		x, err = pgx.CollectExactlyOneRow(rows, scanRow)
	}
	if errors.Is(err, pgx.ErrNoRows) {
		api.RenderError(w, http.StatusNotFound, "TICKET_NOT_FOUND", "Ticket not found.", nil)
		return
	}
	if err != nil {
		m.fail(w, r, err)
		return
	}
	writeJSON(w, x)
}

func (m *me) fail(w http.ResponseWriter, r *http.Request, err error) {
	if r.Context().Err() != nil {
		return // the client went away
	}
	m.log.Error("me/tickets: read failed", "err", err.Error())
	w.Header().Set("Retry-After", "2")
	api.RenderError(w, http.StatusServiceUnavailable, "SERVICE_UNAVAILABLE", "Temporarily unavailable, try again shortly.", nil)
}

// writeJSON answers 200 with v, never cached: a QR is as good as the ticket.
func writeJSON(w http.ResponseWriter, v any) {
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	w.Header().Set("Cache-Control", "no-store")
	_ = json.NewEncoder(w).Encode(v)
}
