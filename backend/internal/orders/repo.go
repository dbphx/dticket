package orders

import (
	"context"
	"errors"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/dticket/backend/internal/catalog"
)

// ErrNotFound: no such order (for this customer).
var ErrNotFound = errors.New("order not found")

// Order is the orders row as the state machine and payments need it.
type Order struct {
	ID, Code, CustomerID, EventID, ShowID string
	Status                                Status
	HoldID                                *string
	Subtotal, Discount, ServiceFee        int64
	PaymentFee, Total, Refunded           int64
	PricingLocked                         bool
	PaidAttemptID, AdmissionJti           *string
	ExpiresAt                             *time.Time
	Version                               int
}

const orderCols = `id::text, code, customer_id::text, event_id::text, show_id::text, status::text, hold_id::text,
  subtotal_amount, discount_amount, service_fee_amount, payment_fee_amount, total_amount, refunded_amount,
  pricing_locked, paid_attempt_id::text, admission_jti, expires_at, version`

func scanOrder(row pgx.Row) (Order, error) {
	var o Order
	var st string
	err := row.Scan(&o.ID, &o.Code, &o.CustomerID, &o.EventID, &o.ShowID, &st, &o.HoldID,
		&o.Subtotal, &o.Discount, &o.ServiceFee, &o.PaymentFee, &o.Total, &o.Refunded,
		&o.PricingLocked, &o.PaidAttemptID, &o.AdmissionJti, &o.ExpiresAt, &o.Version)
	if errors.Is(err, pgx.ErrNoRows) {
		return Order{}, ErrNotFound
	}
	o.Status = Status(st)
	return o, err
}

// LockOrder reads the order FOR UPDATE (lock order: event → show → orders → payment_attempt → …; take
// Service.Sale.LockForSale first). ErrNotFound when it does not exist.
func LockOrder(ctx context.Context, tx pgx.Tx, orderID string) (Order, error) {
	return scanOrder(tx.QueryRow(ctx, `SELECT `+orderCols+` FROM orders WHERE id = $1 FOR UPDATE`, orderID))
}

// ShowOfOrder reads (without a lock) the show of the order, scoped to customerID when it is not "": the
// first read of a path that then takes Service.Sale.LockForSale(show) and LockOrder.
func ShowOfOrder(ctx context.Context, q querier, orderID, customerID string) (string, error) {
	var show string
	err := q.QueryRow(ctx, `SELECT show_id::text FROM orders WHERE id = $1 AND ($2 = '' OR customer_id::text = $2)`,
		orderID, customerID).Scan(&show)
	if errors.Is(err, pgx.ErrNoRows) {
		return "", ErrNotFound
	}
	return show, err
}

// OrderOfHold returns (orderID, showID) of the order owning holdID (no lock).
func OrderOfHold(ctx context.Context, q querier, holdID string) (string, string, error) {
	var id, show string
	err := q.QueryRow(ctx, `SELECT id::text, show_id::text FROM orders WHERE hold_id = $1`, holdID).Scan(&id, &show)
	if errors.Is(err, pgx.ErrNoRows) {
		return "", "", ErrNotFound
	}
	return id, show, err
}

type querier interface {
	QueryRow(ctx context.Context, sql string, args ...any) pgx.Row
	Query(ctx context.Context, sql string, args ...any) (pgx.Rows, error)
}

// OrderView is the buyer's view of an order (02 §9.1, the subset 07 needs). orderId / status are the keys
// the web and e2e already read.
type OrderView struct {
	OrderID    string        `json:"orderId"`
	Status     Status        `json:"status"`
	ShowID     string        `json:"showId"`
	EventSlug  string        `json:"eventSlug"`
	Items      []ItemView    `json:"items"`
	Pricing    PricingView   `json:"pricing"`
	ExpiresAt  *time.Time    `json:"expiresAt"`
	Payments   []PaymentView `json:"payments"`
	BuyerEmail *string       `json:"buyerEmail"` // where the ticket mail goes (the owner sees it in full)
	Refunds    []RefundView  `json:"refunds"`    // the web result page says "đã hoàn tiền" from these (07 §3.4)
}

// RefundView is one refund of the order: kind (CUSTOMER, LATE_PAYMENT, SALE_CANCELLED, …) and status
// (REQUESTED … SUCCEEDED / FAILED / MANUAL_REQUIRED / REJECTED). Amounts and bank data stay internal.
type RefundView struct {
	Kind   string `json:"kind"`
	Status string `json:"status"`
}

type ItemView struct {
	TicketTypeID string  `json:"ticketTypeId"`
	Name         string  `json:"name"`
	SeatLabel    *string `json:"seatLabel,omitempty"`
	UnitPrice    Money   `json:"unitPrice"`
}

type PricingView struct {
	Subtotal   Money `json:"subtotal"`
	PaymentFee Money `json:"paymentFee"`
	Discount   Money `json:"discount"`
	Total      Money `json:"total"`
}

type PaymentView struct {
	AttemptID string  `json:"attemptId"`
	Method    string  `json:"method"`
	Status    string  `json:"status"`
	PayURL    *string `json:"payUrl,omitempty"`
}

// LoadView reads the view of orderID owned by customerID ("" = any owner). ErrNotFound when absent. The event
// slug comes from src's rows (commerce's sale_event, or catalog.event in the rollback); an event commerce
// has no slug for yet gives "".
func LoadView(ctx context.Context, q querier, src catalog.SaleSource, orderID, customerID string) (OrderView, error) {
	var v OrderView
	var st string
	var sub, pay, disc, total int64
	events := "catalog.event" // the rollback: ops/grant-catalog-to-commerce.sql
	if src.Projection() {
		events = "sale_event"
	}
	err := q.QueryRow(ctx, `SELECT o.id::text, o.status::text, o.show_id::text, coalesce(e.slug, ''), o.subtotal_amount,
        o.payment_fee_amount, o.discount_amount, o.total_amount, o.expires_at, nullif(o.buyer_email, '')
      FROM orders o LEFT JOIN `+events+` e ON e.id = o.event_id
     WHERE o.id = $1 AND ($2 = '' OR o.customer_id::text = $2)`, orderID, customerID).
		Scan(&v.OrderID, &st, &v.ShowID, &v.EventSlug, &sub, &pay, &disc, &total, &v.ExpiresAt, &v.BuyerEmail)
	if errors.Is(err, pgx.ErrNoRows) {
		return OrderView{}, ErrNotFound
	}
	if err != nil {
		return OrderView{}, err
	}
	v.Status = Status(st)
	v.Pricing = PricingView{Subtotal: Money(sub), PaymentFee: Money(pay), Discount: Money(disc), Total: Money(total)}
	if v.ExpiresAt != nil {
		t := v.ExpiresAt.UTC()
		v.ExpiresAt = &t
	}
	rows, err := q.Query(ctx, `SELECT i.ticket_type_id::text, tt.name, i.seat_label, i.unit_price
      FROM order_item i JOIN ticket_type tt ON tt.id = i.ticket_type_id WHERE i.order_id = $1 ORDER BY i.id`, orderID)
	if err != nil {
		return OrderView{}, err
	}
	v.Items, err = pgx.CollectRows(rows, func(r pgx.CollectableRow) (ItemView, error) {
		var it ItemView
		var p int64
		err := r.Scan(&it.TicketTypeID, &it.Name, &it.SeatLabel, &p)
		it.UnitPrice = Money(p)
		return it, err
	})
	if err != nil {
		return OrderView{}, err
	}
	rows, err = q.Query(ctx, `SELECT id::text, method, status::text, pay_url FROM payment_attempt
      WHERE order_id = $1 ORDER BY seq`, orderID)
	if err != nil {
		return OrderView{}, err
	}
	v.Payments, err = pgx.CollectRows(rows, func(r pgx.CollectableRow) (PaymentView, error) {
		var p PaymentView
		return p, r.Scan(&p.AttemptID, &p.Method, &p.Status, &p.PayURL)
	})
	if err != nil {
		return OrderView{}, err
	}
	rows, err = q.Query(ctx, `SELECT kind::text, status::text FROM refund WHERE order_id = $1 ORDER BY created_at, id`, orderID)
	if err != nil {
		return OrderView{}, err
	}
	v.Refunds, err = pgx.CollectRows(rows, func(r pgx.CollectableRow) (RefundView, error) {
		var rf RefundView
		return rf, r.Scan(&rf.Kind, &rf.Status)
	})
	if err != nil {
		return OrderView{}, err
	}
	if v.Refunds == nil {
		v.Refunds = []RefundView{}
	}
	if v.Items == nil {
		v.Items = []ItemView{}
	}
	if v.Payments == nil {
		v.Payments = []PaymentView{}
	}
	return v, nil
}
