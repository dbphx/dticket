package orders

// GET /v1/me/orders (GO-API-144): the buyer's orders, newest first, for "Quản lý vé" → "Đơn hàng" (apps/web
// orders-panel.ts). Keyset pagination on (created_at DESC, id DESC) over the orders_customer_created index
// (customer_id, created_at DESC): a page never repeats or skips an order when new ones are created meanwhile
// (they sort before the cursor). The cursor is opaque to the client (base64url of "v1:<created_at µs>:<id>");
// a cursor that does not decode is 400 VALIDATION_FAILED. Every read is scoped to the token's customer: a
// cursor names a position, never an order to read, so a forged one only moves within the buyer's own list.

import (
	"context"
	"encoding/base64"
	"errors"
	"fmt"
	"net/http"
	"strconv"
	"strings"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"

	"github.com/dticket/backend/internal/api"
	"github.com/dticket/backend/internal/catalog"
)

const (
	// ListDefaultLimit / ListMaxLimit bound one page (limit above the max is clamped).
	ListDefaultLimit = 20
	ListMaxLimit     = 50
	cursorPrefix     = "v1:"
)

// OrderSummary is one row of the buyer's order list (no buyer contact, no payment data: GET /v1/me/orders/{id}
// has the detail).
type OrderSummary struct {
	OrderID    string     `json:"orderId"`
	Code       string     `json:"code"`
	Status     Status     `json:"status"`
	EventID    string     `json:"eventId"`
	EventTitle string     `json:"eventTitle"`
	EventSlug  string     `json:"eventSlug"`
	ShowID     string     `json:"showId"`
	ShowName   string     `json:"showName"`
	StartsAt   *time.Time `json:"startsAt"`
	VenueName  string     `json:"venueName"`
	Quantity   int        `json:"quantity"`
	Total      Money      `json:"total"`
	Refunded   Money      `json:"refunded"`
	CreatedAt  time.Time  `json:"createdAt"`
	ExpiresAt  *time.Time `json:"expiresAt"`
	PaidAt     *time.Time `json:"paidAt"`
}

// OrderPage is one page of the list; NextCursor is null on the last page.
type OrderPage struct {
	Items      []OrderSummary `json:"items"`
	NextCursor *string        `json:"nextCursor"`
}

// ListQuery is a parsed GET /v1/me/orders query.
type ListQuery struct {
	Limit    int
	After    *Cursor
	Statuses []Status // empty: every status
}

// Cursor is the position after the last order of a page.
type Cursor struct {
	CreatedAt time.Time
	ID        string
}

// EncodeCursor makes the opaque cursor of c (microsecond precision: timestamptz's).
func EncodeCursor(c Cursor) string {
	raw := cursorPrefix + strconv.FormatInt(c.CreatedAt.UnixMicro(), 10) + ":" + c.ID
	return base64.RawURLEncoding.EncodeToString([]byte(raw))
}

// errBadCursor: the cursor is not one this endpoint made.
var errBadCursor = errors.New("bad cursor")

// DecodeCursor reverses EncodeCursor; anything else is errBadCursor.
func DecodeCursor(s string) (Cursor, error) {
	if s == "" || len(s) > 128 {
		return Cursor{}, errBadCursor
	}
	b, err := base64.RawURLEncoding.DecodeString(s)
	if err != nil || !strings.HasPrefix(string(b), cursorPrefix) {
		return Cursor{}, errBadCursor
	}
	us, id, ok := strings.Cut(strings.TrimPrefix(string(b), cursorPrefix), ":")
	if !ok {
		return Cursor{}, errBadCursor
	}
	n, err := strconv.ParseInt(us, 10, 64)
	if err != nil || n <= 0 {
		return Cursor{}, errBadCursor
	}
	u, err := uuid.Parse(id)
	if err != nil || u.String() != id {
		return Cursor{}, errBadCursor
	}
	return Cursor{CreatedAt: time.UnixMicro(n).UTC(), ID: id}, nil
}

var listStatuses = map[Status]bool{
	StatusPendingPayment: true, StatusPaid: true, StatusFulfilled: true, StatusExpired: true,
	StatusCancelled: true, StatusPartiallyRefunded: true, StatusRefunded: true,
}

// ParseListQuery reads limit (1..∞, clamped to ListMaxLimit; default ListDefaultLimit), cursor and status (a
// comma-separated list of order statuses). A bad value is a *apiError (400 VALIDATION_FAILED).
func ParseListQuery(q map[string][]string) (ListQuery, error) {
	get := func(k string) (string, bool) {
		v, ok := q[k]
		if !ok || len(v) == 0 {
			return "", false
		}
		return v[0], true
	}
	out := ListQuery{Limit: ListDefaultLimit}
	if v, ok := get("limit"); ok {
		n, err := strconv.Atoi(v)
		if err != nil || n < 1 {
			return ListQuery{}, validation("limit must be a positive integer.", map[string]any{"limit": fmt.Sprintf("1..%d", ListMaxLimit)})
		}
		out.Limit = min(n, ListMaxLimit)
	}
	if v, ok := get("cursor"); ok && v != "" {
		c, err := DecodeCursor(v)
		if err != nil {
			return ListQuery{}, validation("Invalid cursor.", map[string]any{"cursor": "invalid"})
		}
		out.After = &c
	}
	if v, ok := get("status"); ok && v != "" {
		seen := map[Status]bool{}
		for _, p := range strings.Split(v, ",") {
			s := Status(strings.TrimSpace(p))
			if !listStatuses[s] {
				return ListQuery{}, validation("Unknown order status.", map[string]any{"status": string(s)})
			}
			if !seen[s] {
				seen[s] = true
				out.Statuses = append(out.Statuses, s)
			}
		}
	}
	return out, nil
}

// ListOrders reads one page of customerID's orders. The event and show display come from src's rows
// (commerce's sale_event / sale_show; catalog's event / show / venue in the rollback); an order whose event
// has no row yet shows empty fields.
func ListOrders(ctx context.Context, q querier, src catalog.SaleSource, customerID string, lq ListQuery) (OrderPage, error) {
	page := OrderPage{Items: []OrderSummary{}}
	cid, err := uuid.Parse(customerID)
	if err != nil { // a token whose sub is not a customer id owns no order
		return page, nil
	}
	join := ` LEFT JOIN sale_event e ON e.id = o.event_id LEFT JOIN sale_show s ON s.id = o.show_id`
	venue := `s.venue_name`
	if !src.Projection() {
		join = ` LEFT JOIN catalog.event e ON e.id = o.event_id LEFT JOIN catalog.show s ON s.id = o.show_id
      LEFT JOIN catalog.venue v ON v.id = s.venue_id`
		venue = `v.name`
	}
	var statuses []string
	for _, s := range lq.Statuses {
		statuses = append(statuses, string(s))
	}
	limit := lq.Limit
	if limit < 1 || limit > ListMaxLimit {
		limit = ListDefaultLimit
	}
	// two query texts, with and without the cursor: the keyset predicate is never behind an "IS NULL OR" (a generic
	// plan would then filter instead of using it as an index condition on orders_customer_created)
	args := []any{cid, statuses, limit + 1}
	where := ` WHERE o.customer_id = $1 AND ($2::text[] IS NULL OR o.status::text = ANY($2::text[]))`
	if lq.After != nil {
		where += ` AND (o.created_at, o.id) < ($4::timestamptz, $5::uuid)`
		args = append(args, lq.After.CreatedAt, lq.After.ID)
	}
	rows, err := q.Query(ctx, `SELECT o.id::text, o.code, o.status::text, o.event_id::text, coalesce(e.title, ''),
        coalesce(e.slug, ''), o.show_id::text, coalesce(s.name, ''), s.starts_at, coalesce(`+venue+`, ''),
        (SELECT count(*) FROM order_item i WHERE i.order_id = o.id)::int, o.total_amount, o.refunded_amount,
        o.created_at, o.expires_at, o.paid_at
      FROM orders o`+join+where+`
     ORDER BY o.created_at DESC, o.id DESC
     LIMIT $3`, args...)
	if err != nil {
		return page, err
	}
	items, err := pgx.CollectRows(rows, func(r pgx.CollectableRow) (OrderSummary, error) {
		var o OrderSummary
		var st string
		var total, refunded int64
		err := r.Scan(&o.OrderID, &o.Code, &st, &o.EventID, &o.EventTitle, &o.EventSlug, &o.ShowID, &o.ShowName,
			&o.StartsAt, &o.VenueName, &o.Quantity, &total, &refunded, &o.CreatedAt, &o.ExpiresAt, &o.PaidAt)
		o.Status, o.Total, o.Refunded = Status(st), Money(total), Money(refunded)
		o.CreatedAt = o.CreatedAt.UTC()
		o.StartsAt, o.ExpiresAt, o.PaidAt = utcPtr(o.StartsAt), utcPtr(o.ExpiresAt), utcPtr(o.PaidAt)
		return o, err
	})
	if err != nil {
		return page, err
	}
	if len(items) > limit {
		items = items[:limit]
		last := items[limit-1]
		next := EncodeCursor(Cursor{CreatedAt: last.CreatedAt, ID: last.OrderID})
		page.NextCursor = &next
	}
	page.Items = items
	return page, nil
}

func utcPtr(t *time.Time) *time.Time {
	if t == nil {
		return nil
	}
	u := t.UTC()
	return &u
}

func (m *Module) list(w http.ResponseWriter, r *http.Request) {
	lq, err := ParseListQuery(r.URL.Query())
	if err != nil {
		m.svc.renderErr(w, r, err)
		return
	}
	p, err := ListOrders(r.Context(), m.svc.pool, m.svc.Sale, api.CustomerID(r.Context()), lq)
	if err != nil {
		m.svc.renderErr(w, r, err)
		return
	}
	w.Header().Set("Cache-Control", "no-store")
	writeJSON(w, http.StatusOK, p)
}
