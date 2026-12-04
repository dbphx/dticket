package orders

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"strconv"
	"time"

	"github.com/go-chi/chi/v5"
	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"

	"github.com/dticket/backend/internal/api"
	"github.com/dticket/backend/internal/catalog"
	"github.com/dticket/backend/internal/guard"
	"github.com/dticket/backend/internal/idempotency"
	"github.com/dticket/backend/internal/inventory"
	"github.com/dticket/backend/internal/jobs"
	"github.com/dticket/backend/internal/outbox"
	"github.com/dticket/backend/internal/pgerr"
	"github.com/dticket/backend/internal/platform/auditlog"
)

// Request bounds (checked before any SQL).
const (
	maxItems = 20
	maxQty   = 50
	maxSeats = 50
)

// QueueHoldExpire is the job queue of hold expiry (07 §6), dedupe key "hold:<holdId>".
const QueueHoldExpire = "hold.expire"

// holdExpireDelay: the job runs this long after expires_at (07 §6).
const holdExpireDelay = 2 * time.Second

type createReq struct {
	ShowID string `json:"showId"`
	Items  []struct {
		TicketTypeID string `json:"ticketTypeId"`
		Qty          int    `json:"qty"`
	} `json:"items"`
	Seats []string `json:"seats"`
	// TurnstileToken is checked before the guard (antibot.go); accepted here so the strict decode passes.
	TurnstileToken string `json:"turnstileToken"`
}

func parseCreate(r *http.Request) (createReq, error) {
	var in createReq
	if err := decodeStrict(r, &in); err != nil {
		return in, err
	}
	if _, err := uuid.Parse(in.ShowID); err != nil {
		return in, validation("showId must be a uuid.", map[string]any{"field": "showId"})
	}
	if len(in.Items) == 0 && len(in.Seats) == 0 {
		return in, validation("Choose tickets (items) or seats.", map[string]any{"field": "items"})
	}
	if len(in.Items) > maxItems {
		return in, validation("Too many items.", map[string]any{"field": "items", "max": maxItems})
	}
	for i, it := range in.Items {
		if _, err := uuid.Parse(it.TicketTypeID); err != nil {
			return in, validation("ticketTypeId must be a uuid.", map[string]any{"field": fmt.Sprintf("items[%d].ticketTypeId", i)})
		}
		if it.Qty < 1 || it.Qty > maxQty {
			return in, validation("qty must be between 1 and 50.", map[string]any{"field": fmt.Sprintf("items[%d].qty", i), "min": 1, "max": maxQty})
		}
	}
	if len(in.TurnstileToken) > MaxTurnstileToken {
		return in, validation("turnstileToken is too long.", map[string]any{"field": "turnstileToken", "maxLength": MaxTurnstileToken})
	}
	if len(in.Seats) > maxSeats {
		return in, validation("Too many seats.", map[string]any{"field": "seats", "max": maxSeats})
	}
	for i, s := range in.Seats {
		if _, err := uuid.Parse(s); err != nil {
			return in, validation("seats must be uuids.", map[string]any{"field": fmt.Sprintf("seats[%d]", i)})
		}
	}
	return in, nil
}

// showInfo is the non-locking pre-tx read of the show (07 §3.1 "ngoài tx").
type showInfo struct {
	EventID, Slug string
	TTL           time.Duration
	Limit         int
	TTNames       map[string]string
}

func (s *Service) readShow(ctx context.Context, showID string) (showInfo, error) {
	var si showInfo
	var ttl int
	var err error
	if s.Sale.Projection() {
		// a placeholder (a command's row before its first snapshot) has no slug / TTL yet: not on sale
		var slug *string
		var ttlp, limit *int
		err = s.pool.QueryRow(ctx, `SELECT s.event_id::text, e.slug, e.hold_ttl_seconds,
            coalesce(s.max_per_customer, e.max_per_customer_per_show)
          FROM sale_show s JOIN sale_event e ON e.id = s.event_id WHERE s.id = $1`, showID).
			Scan(&si.EventID, &slug, &ttlp, &limit)
		if err == nil && (slug == nil || ttlp == nil || limit == nil) {
			return si, catalog.ErrSalesClosed
		}
		if err == nil {
			si.Slug, ttl, si.Limit = *slug, *ttlp, *limit
		}
	} else {
		err = s.pool.QueryRow(ctx, `SELECT s.event_id::text, e.slug, e.hold_ttl_seconds,
            coalesce(s.max_tickets_per_customer, e.max_tickets_per_customer_per_show)
          FROM catalog.show s JOIN catalog.event e ON e.id = s.event_id WHERE s.id = $1`, showID).Scan(&si.EventID, &si.Slug, &ttl, &si.Limit)
	}
	if errors.Is(err, pgx.ErrNoRows) {
		return si, catalog.ErrSalesClosed
	}
	if err != nil {
		return si, err
	}
	si.TTL = time.Duration(ttl) * time.Second
	// ticket type names: commerce's inventory rows carry catalog's definition columns (projected from the
	// event-state snapshot, plan services-split Task 11); the rollback reads catalog's definitions
	names := `SELECT id::text, name FROM ticket_type WHERE show_id = $1`
	if !s.Sale.Projection() {
		names = `SELECT id::text, name FROM catalog.ticket_type WHERE show_id = $1`
	}
	rows, err := s.pool.Query(ctx, names, showID)
	if err != nil {
		return si, err
	}
	si.TTNames = map[string]string{}
	var id, name string
	_, err = pgx.ForEachRow(rows, []any{&id, &name}, func() error { si.TTNames[id] = name; return nil })
	return si, err
}

// create is POST /v1/me/orders (07 §3.1).
func (m *Module) create(w http.ResponseWriter, r *http.Request) {
	in, err := parseCreate(r)
	if err != nil {
		m.svc.renderErr(w, r, err)
		return
	}
	e, _ := idempotency.FromContext(r.Context())
	b, _ := r.Context().Value(buyerKey{}).(buyer)
	ctx, cancel := detach(r)
	defer cancel()
	status, body, err := m.svc.Create(ctx, CreateInput{
		CustomerID: api.CustomerID(r.Context()), Key: e.Key, Entry: e, Buyer: b,
		AdmissionJti: guard.AdmissionJti(r.Context()), Req: in,
	})
	if err != nil {
		m.svc.renderErr(w, r, err)
		return
	}
	if status == http.StatusCreated {
		var v struct {
			OrderID string `json:"orderId"`
		}
		if json.Unmarshal(body, &v) == nil && v.OrderID != "" {
			auditlog.With(r.Context(), auditlog.KeyOrderID, v.OrderID)
			m.afterCreate(r, v.OrderID, in)
		}
	}
	if _, err := uuid.Parse(in.ShowID); err == nil { // a client string: only a UUID becomes the record's show
		auditlog.With(r.Context(), auditlog.KeyShowID, in.ShowID)
	}
	writeCompleted(w, status, body)
}

// CreateInput is one create-order request.
type CreateInput struct {
	CustomerID, Key string
	Entry           idempotency.Entry
	Buyer           buyer
	AdmissionJti    string
	Req             createReq
}

// Create runs the create-order transaction and returns (201, body), or (200, body) when the order of this
// deterministic id already exists (lost idempotency row, 07 §4.2 row 3). Errors are rendered by renderErr.
func (s *Service) Create(ctx context.Context, in CreateInput) (int, []byte, error) {
	orderID := OrderID(in.CustomerID, in.Key)
	si, err := s.readShow(ctx, in.Req.ShowID)
	if err != nil {
		return 0, nil, salesClosedOr(err, "NOT_FOUND")
	}
	items := make([]inventory.Item, len(in.Req.Items))
	for i, it := range in.Req.Items {
		items[i] = inventory.Item{TicketTypeID: it.TicketTypeID, Qty: it.Qty}
	}
	body, err := pgerr.TxRetry(ctx, s.pool, true, func(tx pgx.Tx) ([]byte, error) {
		st, err := s.Sale.LockForSale(ctx, tx, in.Req.ShowID)
		if err != nil {
			return nil, salesClosedOr(err, closedReason(st))
		}
		h, err := inventory.CreateHold(ctx, tx, inventory.HoldRequest{OrderID: orderID, ShowID: in.Req.ShowID,
			CustomerID: in.CustomerID, Items: items, SeatIDs: in.Req.Seats, TTL: si.TTL, Limit: si.Limit})
		if err != nil {
			return nil, err
		}
		v, err := s.insertOrder(ctx, tx, orderID, in, si, h)
		if err != nil {
			return nil, err
		}
		body, err := json.Marshal(v)
		if err != nil {
			return nil, err
		}
		return body, s.idem.CompleteTx(ctx, tx, in.Entry, http.StatusCreated, body)
	})
	if err == nil {
		return http.StatusCreated, body, nil
	}
	if ownOrderExists(err, orderID) {
		return s.recoverOrder(ctx, in, orderID)
	}
	if in.AdmissionJti != "" && pgerr.Is(err, "23505", "orders_one_live_per_admission") {
		return 0, nil, s.admissionUsed(ctx, in.AdmissionJti)
	}
	return 0, nil, err
}

// admissionUsed is 409 ADMISSION_USED (GO-API-124 F4, W5) naming the admission's live order, so the web can
// send the buyer to it (details.orderId; absent if it ended in between).
func (s *Service) admissionUsed(ctx context.Context, jti string) error {
	details := map[string]any{}
	var id string
	if err := s.pool.QueryRow(ctx, `SELECT id::text FROM orders WHERE admission_jti = $1
        AND status NOT IN ('EXPIRED', 'CANCELLED') AND NOT admission_dup`, jti).Scan(&id); err == nil {
		details["orderId"] = id
	}
	return &apiError{Status: http.StatusConflict, Code: "ADMISSION_USED", Message: "This waiting-room turn already has an order.",
		Details: details}
}

// ownOrderExists: the create failed because this deterministic order id is already taken — the hold of a
// committed earlier run is still ACTIVE (ACTIVE_ORDER_EXISTS naming our id), or the hold / order insert hit
// hold.order_id UNIQUE / orders_pkey (23505).
func ownOrderExists(err error, orderID string) bool {
	if ie, ok := inventory.AsError(err); ok && ie.Code == "ACTIVE_ORDER_EXISTS" {
		id, _ := ie.Details["orderId"].(string)
		return id == orderID
	}
	return pgerr.Is(err, "23505", "hold_order_id_key") || pgerr.Is(err, "23505", "orders_pkey")
}

// recoverOrder answers 200 with the existing order (it must be the customer's: the id is derived from the
// customer id) and records that answer for the key.
func (s *Service) recoverOrder(ctx context.Context, in CreateInput, orderID string) (int, []byte, error) {
	body, err := pgerr.TxRetry(ctx, s.pool, false, func(tx pgx.Tx) ([]byte, error) {
		v, err := LoadView(ctx, tx, s.Sale, orderID, in.CustomerID)
		if errors.Is(err, ErrNotFound) {
			// a hold carries our order id but no order row exists: should never happen (they commit together)
			s.log.Error("orders: hold without its order", "orderId", orderID, "customerId", in.CustomerID)
			return nil, &apiError{Status: http.StatusConflict, Code: "ACTIVE_ORDER_EXISTS", Message: inventoryMessage("ACTIVE_ORDER_EXISTS"),
				Details: map[string]any{"orderId": orderID}}
		}
		if err != nil {
			return nil, err
		}
		body, err := json.Marshal(v)
		if err != nil {
			return nil, err
		}
		return body, s.idem.CompleteTx(ctx, tx, in.Entry, http.StatusOK, body)
	})
	if err != nil {
		return 0, nil, err
	}
	return http.StatusOK, body, nil
}

func closedReason(st catalog.SaleState) string {
	switch {
	case st.EventStatus == "CANCELLED" || st.ShowStatus == "CANCELLED":
		return "CANCELLED"
	case st.EventStatus == "ENDED" || st.ShowStatus == "ENDED":
		return "ENDED"
	case st.Stopped:
		return "STOPPED"
	}
	return "NOT_ON_SALE"
}

func salesClosedOr(err error, reason string) error {
	if errors.Is(err, catalog.ErrSalesClosed) {
		return &apiError{Status: http.StatusConflict, Code: "SALES_CLOSED", Message: "Sales are closed for this show.",
			Details: map[string]any{"reason": reason}}
	}
	return err
}

// insertOrder writes the order, its items and history, the expiry job and order.created (07 §3.1) and
// returns the view of what it wrote.
func (s *Service) insertOrder(ctx context.Context, tx pgx.Tx, orderID string, in CreateInput, si showInfo, h inventory.Hold) (OrderView, error) {
	lines := make([]PriceLine, len(h.Items))
	for i, it := range h.Items {
		lines[i] = PriceLine{Key: strconv.Itoa(i), TicketTypeID: it.TicketTypeID, UnitPrice: it.UnitPrice}
	}
	p := PriceOrder(lines, "", s.Fees)
	snapshot := map[string]any{"rulesVersion": p.RulesVersion, "pricing": p, "fees": s.Fees}
	now := time.Now()
	var jti *string
	if in.AdmissionJti != "" {
		jti = &in.AdmissionJti
	}
	inserted := false
	for salt := 0; salt < 8 && !inserted; salt++ {
		// a taken code (orders.code UNIQUE) is skipped, not raised: the tx stays usable; a taken id (PK) raises 23505
		tag, err := tx.Exec(ctx, `INSERT INTO orders (id, code, customer_id, event_id, show_id, status, hold_id,
            subtotal_amount, discount_amount, service_fee_amount, payment_fee_amount, total_amount, pricing_snapshot,
            buyer_name, buyer_email, buyer_phone, expires_at, channel, admission_jti)
          VALUES ($1, $2, $3, $4, $5, 'PENDING_PAYMENT', $6, $7, $8, $9, $10, $11, $12, $13, $14, $15, $16, 'web', $17)
          ON CONFLICT (code) DO NOTHING`,
			orderID, orderCode(orderID, now, salt), in.CustomerID, si.EventID, in.Req.ShowID, h.ID,
			p.Subtotal, p.Discount, p.ServiceFee, p.PaymentFee, p.Total, snapshot,
			in.Buyer.Name, in.Buyer.Email, in.Buyer.Phone, h.ExpiresAt, jti)
		if err != nil {
			return OrderView{}, err
		}
		inserted = tag.RowsAffected() == 1
	}
	if !inserted {
		return OrderView{}, fmt.Errorf("orders: no free order code for %s", orderID)
	}

	n := len(h.Items)
	ids := make([]string, n)
	tts := make([]string, n)
	seats := make([]*string, n)
	labels := make([]*string, n)
	prices := make([]int64, n)
	fees := make([]int64, n)
	v := OrderView{OrderID: orderID, Status: StatusPendingPayment, ShowID: in.Req.ShowID, EventSlug: si.Slug,
		Items: make([]ItemView, n), Payments: []PaymentView{}, Refunds: []RefundView{},
		Pricing: PricingView{Subtotal: Money(p.Subtotal), PaymentFee: Money(p.PaymentFee), Discount: Money(p.Discount), Total: Money(p.Total)}}
	exp := h.ExpiresAt.UTC()
	v.ExpiresAt = &exp
	v.BuyerEmail = in.Buyer.Email
	for i, it := range h.Items {
		id, err := uuid.NewV7() // monotonic within the process: LoadView's ORDER BY id keeps this order
		if err != nil {
			return OrderView{}, err
		}
		ids[i], tts[i], seats[i], labels[i] = id.String(), it.TicketTypeID, it.ShowSeatID, it.SeatLabel
		prices[i], fees[i] = it.UnitPrice, p.Items[i].ServiceFee
		v.Items[i] = ItemView{TicketTypeID: it.TicketTypeID, Name: si.TTNames[it.TicketTypeID], SeatLabel: it.SeatLabel, UnitPrice: Money(it.UnitPrice)}
	}
	if _, err := tx.Exec(ctx, `INSERT INTO order_item (id, order_id, ticket_type_id, show_seat_id, seat_label, unit_price, service_fee_amount)
      SELECT t.id, $1, t.tt, t.seat, t.label, t.price, t.fee
        FROM unnest($2::uuid[], $3::uuid[], $4::text[]::uuid[], $5::text[], $6::bigint[], $7::bigint[]) AS t(id, tt, seat, label, price, fee)`,
		orderID, ids, tts, seats, labels, prices, fees); err != nil {
		return OrderView{}, err
	}
	if _, err := tx.Exec(ctx, `INSERT INTO order_status_history (order_id, from_status, to_status, reason, actor_type, actor_id)
      VALUES ($1, NULL, 'PENDING_PAYMENT', $2, 'CUSTOMER', $3)`, orderID, ReasonCreated, in.CustomerID); err != nil {
		return OrderView{}, err
	}
	if err := jobs.Enqueue(ctx, tx, QueueHoldExpire, "hold:"+h.ID, holdJob{HoldID: h.ID, OrderID: orderID},
		h.ExpiresAt.Add(holdExpireDelay)); err != nil {
		return OrderView{}, err
	}
	// eventId, admissionJti, holdExpiresAt: the waiting room's carried-buyer projection (plan services-split Task 13)
	created := map[string]any{
		"orderId": orderID, "customerId": in.CustomerID, "showId": in.Req.ShowID, "channel": "web", "total": Money(p.Total),
		"eventId": si.EventID, "holdExpiresAt": h.ExpiresAt.UTC().Format(time.RFC3339Nano),
	}
	if in.AdmissionJti != "" {
		created["admissionJti"] = in.AdmissionJti
	}
	if err := outbox.Add(ctx, tx, "order", orderID, "order.created", created); err != nil {
		return OrderView{}, err
	}
	return v, nil
}

// cancel is POST /v1/me/orders/{id}/cancel (07 §3.4): idempotent by state.
func (m *Module) cancel(w http.ResponseWriter, r *http.Request) {
	id := chi.URLParam(r, "id")
	if _, err := uuid.Parse(id); err != nil {
		notFound(w)
		return
	}
	e, _ := idempotency.FromContext(r.Context())
	auditlog.With(r.Context(), auditlog.KeyOrderID, id)
	ctx, cancel := detach(r)
	defer cancel()
	body, err := m.svc.Cancel(ctx, id, api.CustomerID(r.Context()), e)
	if err != nil {
		m.svc.renderErr(w, r, err)
		return
	}
	writeCompleted(w, http.StatusOK, body)
}

// Cancel moves the customer's PENDING_PAYMENT order to CANCELLED and releases its hold; an order already
// CANCELLED answers its view again; PAID / EXPIRED / … → 409 ORDER_NOT_PENDING (02 §9.1).
func (s *Service) Cancel(ctx context.Context, orderID, customerID string, e idempotency.Entry) ([]byte, error) {
	return pgerr.TxRetry(ctx, s.pool, true, func(tx pgx.Tx) ([]byte, error) {
		show, err := ShowOfOrder(ctx, tx, orderID, customerID)
		if errors.Is(err, ErrNotFound) {
			return nil, &apiError{Status: http.StatusNotFound, Code: "ORDER_NOT_FOUND", Message: "Order not found."}
		}
		if err != nil {
			return nil, err
		}
		// lock order event → show → orders; a closed sale does not stop a cancel
		if _, err := s.Sale.LockForSale(ctx, tx, show); err != nil && !errors.Is(err, catalog.ErrSalesClosed) {
			return nil, err
		}
		o, err := LockOrder(ctx, tx, orderID)
		if err != nil {
			return nil, err
		}
		switch o.Status {
		case StatusCancelled:
		case StatusPendingPayment:
			if o.HoldID != nil {
				if _, err := inventory.ReleaseHold(ctx, tx, *o.HoldID, ReasonCustomerCancel); err != nil {
					return nil, err
				}
			}
			if _, err := TransitionBy(ctx, tx, orderID, []Status{StatusPendingPayment}, StatusCancelled,
				ReasonCustomerCancel, ActorCustomer, nil); err != nil {
				return nil, err
			}
			if err := outbox.Add(ctx, tx, "order", orderID, "order.cancelled", map[string]any{
				"orderId": orderID, "customerId": o.CustomerID, "showId": o.ShowID, "reason": ReasonCustomerCancel,
			}); err != nil {
				return nil, err
			}
		default:
			return nil, &apiError{Status: http.StatusConflict, Code: "ORDER_NOT_PENDING",
				Message: "This order is no longer waiting for payment.", Details: map[string]any{"status": o.Status}}
		}
		v, err := LoadView(ctx, tx, s.Sale, orderID, customerID)
		if err != nil {
			return nil, err
		}
		body, err := json.Marshal(v)
		if err != nil {
			return nil, err
		}
		return body, s.idem.CompleteTx(ctx, tx, e, http.StatusOK, body)
	})
}

// renderErr maps a create / cancel / get failure to the API answer (07 §3.1 codes). An overload or failover
// error (pgerr.Unavailable) while the client is still connected is 503 + Retry-After, not 500.
func (s *Service) renderErr(w http.ResponseWriter, r *http.Request, err error) {
	var ae *apiError
	switch {
	case errors.As(err, &ae):
		api.RenderError(w, ae.Status, ae.Code, ae.Message, ae.Details)
	case errors.Is(err, idempotency.ErrNotOwned):
		// another run owns or completed the key: its result is the answer, the client retries
		idempotency.Skip(w)
		w.Header().Set("Retry-After", "1")
		api.RenderError(w, http.StatusConflict, "IDEMPOTENCY_IN_PROGRESS", "A request with this Idempotency-Key is in progress.", nil)
	case pgerr.Is(err, "23505", "orders_one_live_per_admission"):
		// GO-API-124 F4 (W5): a path other than Create (which names the order, admissionUsed) hit the index
		api.RenderError(w, http.StatusConflict, "ADMISSION_USED", "This waiting-room turn already has an order.", nil)
	case errors.Is(err, inventory.ErrBusy) || pgerr.Code(err) == "55P03" || pgerr.Code(err) == "57014":
		w.Header().Set("Retry-After", "1")
		api.RenderError(w, http.StatusServiceUnavailable, "INVENTORY_BUSY", "Too many buyers right now, try again shortly.", nil)
	case r.Context().Err() == nil && pgerr.Unavailable(err):
		s.log.Warn("orders: database unavailable", "err", err.Error())
		api.RenderUnavailable(w)
	default:
		if ie, ok := inventory.AsError(err); ok {
			api.RenderError(w, ie.Status, ie.Code, inventoryMessage(ie.Code), ie.Details)
			return
		}
		s.log.Error("orders: request failed", "err", err.Error())
		api.RenderError(w, http.StatusInternalServerError, "INTERNAL", "Internal error.", nil)
	}
}

func inventoryMessage(code string) string {
	switch code {
	case "SOLD_OUT":
		return "Sold out."
	case "INSUFFICIENT_QUANTITY":
		return "Not enough tickets left."
	case "SEAT_UNAVAILABLE":
		return "Some seats are no longer available."
	case "QUANTITY_LIMIT_EXCEEDED":
		return "Ticket limit exceeded."
	case "ACTIVE_ORDER_EXISTS":
		return "You already have an order waiting for payment for this show."
	case "SALES_CLOSED":
		return "Sales are closed for this ticket type."
	}
	return "The tickets could not be held."
}
