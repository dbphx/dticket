package commercehttp

import (
	"context"
	"encoding/base64"
	"encoding/csv"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"regexp"
	"strconv"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"

	"github.com/dticket/backend/internal/api"
	"github.com/dticket/backend/internal/pgerr"
	"github.com/dticket/backend/internal/platform"
)

// ---------- sales reconciliation report ("Đối soát bán vé", GO-API-129) ----------
//
// Read-only: the sold tickets with their buyer and their payment, for staff to reconcile against the gateway's
// statement. Only commerce's own tables (orders, order_item, payment_attempt and its projections sale_event /
// sale_show / ticket_type).
//
//	GET /v1/admin/sales             one row per order item (= one ticket), newest first, keyset paged
//	GET /v1/admin/sales/summary     totals + by provider/method + by ticket type, same filters
//	GET /v1/admin/sales/export.csv  the list as CSV (BOM, formula guard), ≤ SalesExportMaxRows rows, audited
//
// Filters: eventId, showId, provider, method, status, from, to (RFC 3339; from ≤ t < to), q.
//
// Which orders: by default every order that was ever paid (paid_at IS NOT NULL, whatever its status now),
// ordered by paid_at; from / to are on paid_at. status = PAID | FULFILLED | PARTIALLY_REFUNDED | REFUNDED
// narrows that set. status = PENDING_PAYMENT | EXPIRED | CANCELLED lists orders of that status, paid or not,
// ordered by created_at (from / to are then on created_at) and needs eventId or showId: there is no index on
// (status, created_at) alone and the report must not scan the whole table.
//
// q is an exact match (no %x% scan) on one of: the order code, the buyer's e-mail (case-insensitive), the
// buyer's phone (0… / 84… are also tried as +84…), a gateway transaction id (provider_txn_id) or our reference
// at the gateway (provider_ref) of any attempt of the order. Each is one index lookup (commerce/00012 adds the
// two buyer indexes).
//
// Every query runs in a READ ONLY transaction under SET LOCAL statement_timeout (PgBouncer transaction mode:
// no session state); a timeout answers 503 REPORT_TIMEOUT.

const (
	salesDefaultLimit = 50
	// SalesMaxLimit is the largest page of GET /v1/admin/sales.
	SalesMaxLimit = 200
	// SalesExportMaxRows is the most rows export.csv writes; a larger result is refused (422 EXPORT_TOO_LARGE).
	SalesExportMaxRows = 50000
	// salesTypeGroupsMax caps byTicketType of the summary (byTicketTypeTruncated says when it cut).
	salesTypeGroupsMax = 500

	salesQueryTimeout  = "10s"
	salesExportTimeout = "60s"
)

var (
	salesPaidStatuses   = map[string]bool{"PAID": true, "FULFILLED": true, "PARTIALLY_REFUNDED": true, "REFUNDED": true}
	salesUnpaidStatuses = map[string]bool{"PENDING_PAYMENT": true, "EXPIRED": true, "CANCELLED": true}
	salesProviders      = map[string]bool{"VNPAY": true, "MOMO": true, "ZALOPAY": true, "FREE": true, "OFFLINE": true, "MOCK": true}
	salesMethodRe       = regexp.MustCompile(`^[A-Za-z0-9_-]{1,40}$`)
	salesPhoneRe        = regexp.MustCompile(`^\+?[0-9]{8,15}$`)
)

// salesFilter is the validated query of the three routes.
type salesFilter struct {
	eventID, showID  string
	provider, method string
	status           string
	from, to         *time.Time
	q                string
}

// byCreated: the status asked for is one an unpaid order has, so the list is ordered (and from / to filter)
// by created_at instead of paid_at.
func (f salesFilter) byCreated() bool { return salesUnpaidStatuses[f.status] }

func (f salesFilter) timeCol() string {
	if f.byCreated() {
		return "o.created_at"
	}
	return "o.paid_at"
}

// audit is the filter as written to audit_log.
func (f salesFilter) audit() map[string]any {
	out := map[string]any{}
	for k, v := range map[string]string{"eventId": f.eventID, "showId": f.showID, "provider": f.provider, "method": f.method,
		"status": f.status, "q": f.q} {
		if v != "" {
			out[k] = v
		}
	}
	if f.from != nil {
		out["from"] = f.from.UTC().Format(time.RFC3339)
	}
	if f.to != nil {
		out["to"] = f.to.UTC().Format(time.RFC3339)
	}
	return out
}

func parseSalesFilter(q map[string][]string) (salesFilter, []string) {
	get := func(k string) string {
		if v := q[k]; len(v) > 0 {
			return strings.TrimSpace(v[0])
		}
		return ""
	}
	var f salesFilter
	var issues []string
	f.eventID, f.showID = strings.ToLower(get("eventId")), strings.ToLower(get("showId"))
	if f.eventID != "" && !uuidRe.MatchString(f.eventID) {
		issues = append(issues, "eventId: invalid format")
	}
	if f.showID != "" && !uuidRe.MatchString(f.showID) {
		issues = append(issues, "showId: invalid format")
	}
	if f.provider = strings.ToUpper(get("provider")); f.provider != "" && !salesProviders[f.provider] {
		issues = append(issues, "provider: must be VNPAY, MOMO, ZALOPAY, FREE, OFFLINE or MOCK")
	}
	if f.method = get("method"); f.method != "" && !salesMethodRe.MatchString(f.method) {
		issues = append(issues, "method: invalid format")
	}
	f.status = strings.ToUpper(get("status"))
	switch {
	case f.status == "" || salesPaidStatuses[f.status]:
	case salesUnpaidStatuses[f.status]:
		if f.eventID == "" && f.showID == "" {
			issues = append(issues, "status: "+f.status+" needs eventId or showId")
		}
	default:
		issues = append(issues, "status: must be PAID, FULFILLED, PARTIALLY_REFUNDED, REFUNDED, PENDING_PAYMENT, EXPIRED or CANCELLED")
	}
	for _, k := range []string{"from", "to"} {
		v := get(k)
		if v == "" {
			continue
		}
		t, err := time.Parse(time.RFC3339, v)
		if err != nil {
			issues = append(issues, k+": must be an RFC 3339 time")
			continue
		}
		if k == "from" {
			f.from = &t
		} else {
			f.to = &t
		}
	}
	if f.from != nil && f.to != nil && !f.from.Before(*f.to) {
		issues = append(issues, "to: must be after from")
	}
	if f.q = get("q"); f.q != "" {
		if n := utf8.RuneCountInString(f.q); n < 3 || n > 100 || !platform.ValidText(f.q) {
			issues = append(issues, "q: length must be 3..100")
		}
	}
	return f, issues
}

// phoneVariants: the spellings of a phone number to look up (buyer_phone is stored as +84…): as typed
// (separators dropped), and a leading 0 or 84 turned into +84. nil when q is not a phone number.
func phoneVariants(q string) []string {
	p := strings.NewReplacer(" ", "", ".", "", "-", "", "(", "", ")", "").Replace(q)
	if !salesPhoneRe.MatchString(p) {
		return nil
	}
	out := []string{p}
	switch {
	case strings.HasPrefix(p, "0"):
		out = append(out, "+84"+p[1:])
	case strings.HasPrefix(p, "84"):
		out = append(out, "+"+p)
	case !strings.HasPrefix(p, "+"):
		out = append(out, "+"+p)
	}
	return out
}

// where is the filter as SQL on o (orders) and pa (the order's paid attempt, LEFT JOINed); args are appended
// to args.
func (f salesFilter) where(args []any) (string, []any) {
	var conds []string
	add := func(cond string, v any) {
		args = append(args, v)
		conds = append(conds, fmt.Sprintf(cond, len(args)))
	}
	if f.byCreated() {
		add("o.status = $%d::order_status", f.status)
	} else {
		conds = append(conds, "o.paid_at IS NOT NULL")
		if f.status != "" {
			add("o.status = $%d::order_status", f.status)
		}
	}
	if f.eventID != "" {
		add("o.event_id = $%d::uuid", f.eventID)
	}
	if f.showID != "" {
		add("o.show_id = $%d::uuid", f.showID)
	}
	if f.provider != "" {
		add("pa.provider = $%d::payment_provider", f.provider)
	}
	if f.method != "" {
		add("pa.method = $%d", f.method)
	}
	if f.from != nil {
		add(f.timeCol()+" >= $%d", *f.from)
	}
	if f.to != nil {
		add(f.timeCol()+" < $%d", *f.to)
	}
	if f.q != "" {
		// each branch is one index lookup: orders_code_key, orders_buyer_email, orders_buyer_phone,
		// pa_provider_txn_uq and pa_provider_ref_uq (provider = ANY(all) keeps the leading column usable)
		args = append(args, f.q)
		raw := len(args)
		args = append(args, strings.ToUpper(f.q))
		code := len(args)
		args = append(args, strings.ToLower(f.q))
		email := len(args)
		hits := fmt.Sprintf(`SELECT id FROM orders WHERE code = $%d
        UNION ALL SELECT id FROM orders WHERE buyer_email IS NOT NULL AND lower(buyer_email) = $%d
        UNION ALL SELECT order_id FROM payment_attempt
                   WHERE provider = ANY(enum_range(NULL::payment_provider)) AND provider_txn_id = $%d
        UNION ALL SELECT order_id FROM payment_attempt
                   WHERE provider = ANY(enum_range(NULL::payment_provider)) AND provider_ref = $%d`, code, email, raw, raw)
		if phones := phoneVariants(f.q); phones != nil {
			args = append(args, phones)
			hits += fmt.Sprintf(`
        UNION ALL SELECT id FROM orders WHERE buyer_phone IS NOT NULL AND buyer_phone = ANY($%d::text[])`, len(args))
		}
		conds = append(conds, "o.id IN ("+hits+")")
	}
	return strings.Join(conds, " AND "), args
}

// SaleRow is one sold ticket (order item) with its order, buyer and payment. Money is integer VND.
type SaleRow struct {
	ItemID           string     `json:"itemId"`
	ItemStatus       string     `json:"itemStatus"` // ACTIVE | REFUND_PENDING | REFUNDED
	OrderID          string     `json:"orderId"`
	OrderCode        string     `json:"orderCode"`
	OrderStatus      string     `json:"orderStatus"`
	EventID          string     `json:"eventId"`
	EventTitle       *string    `json:"eventTitle"`
	ShowID           string     `json:"showId"`
	ShowName         *string    `json:"showName"`
	ShowStartsAt     *time.Time `json:"showStartsAt"`
	TicketTypeID     string     `json:"ticketTypeId"`
	TicketTypeName   string     `json:"ticketTypeName"`
	SeatLabel        *string    `json:"seatLabel"`
	UnitPrice        int64      `json:"unitPrice"`
	DiscountAmount   int64      `json:"discountAmount"`
	ServiceFeeAmount int64      `json:"serviceFeeAmount"`
	RefundedAmount   int64      `json:"refundedAmount"`
	BuyerName        *string    `json:"buyerName"`
	BuyerEmail       *string    `json:"buyerEmail"`
	BuyerPhone       *string    `json:"buyerPhone"`
	CustomerID       string     `json:"customerId"`
	CreatedAt        time.Time  `json:"createdAt"`
	PaidAt           *time.Time `json:"paidAt"`
	// the order's paid attempt (orders.paid_attempt_id); all null for an order without one
	Provider         *string `json:"provider"`
	Method           *string `json:"method"`
	ProviderRef      *string `json:"providerRef"`
	ProviderTxnID    *string `json:"providerTxnId"`
	AttemptAmount    *int64  `json:"attemptAmount"`
	PaymentFeeAmount *int64  `json:"paymentFeeAmount"`
	// order-level amounts: the same on every item row of the order (never sum them over rows)
	OrderTotalAmount    int64 `json:"orderTotalAmount"`
	OrderRefundedAmount int64 `json:"orderRefundedAmount"`
}

const salesCols = `oi.id::text, oi.status, o.id::text, o.code, o.status::text, o.event_id::text, se.title, o.show_id::text,
    ss.name, ss.starts_at, oi.ticket_type_id::text, tt.name, oi.seat_label, oi.unit_price, oi.discount_amount,
    oi.service_fee_amount, oi.refunded_amount, o.buyer_name, o.buyer_email, o.buyer_phone, o.customer_id::text,
    o.created_at, o.paid_at, pa.provider::text, pa.method, pa.provider_ref, pa.provider_txn_id, pa.amount,
    pa.payment_fee_amount, o.total_amount, o.refunded_amount`

const salesFrom = ` FROM orders o
    JOIN order_item oi ON oi.order_id = o.id
    JOIN ticket_type tt ON tt.id = oi.ticket_type_id
    LEFT JOIN payment_attempt pa ON pa.id = o.paid_attempt_id
    LEFT JOIN sale_event se ON se.id = o.event_id
    LEFT JOIN sale_show ss ON ss.id = o.show_id`

func scanSale(rows pgx.Row) (SaleRow, error) {
	var s SaleRow
	err := rows.Scan(&s.ItemID, &s.ItemStatus, &s.OrderID, &s.OrderCode, &s.OrderStatus, &s.EventID, &s.EventTitle, &s.ShowID,
		&s.ShowName, &s.ShowStartsAt, &s.TicketTypeID, &s.TicketTypeName, &s.SeatLabel, &s.UnitPrice, &s.DiscountAmount,
		&s.ServiceFeeAmount, &s.RefundedAmount, &s.BuyerName, &s.BuyerEmail, &s.BuyerPhone, &s.CustomerID,
		&s.CreatedAt, &s.PaidAt, &s.Provider, &s.Method, &s.ProviderRef, &s.ProviderTxnID, &s.AttemptAmount,
		&s.PaymentFeeAmount, &s.OrderTotalAmount, &s.OrderRefundedAmount)
	return s, err
}

// salesCursor is the keyset position: the sort time, order id and item id of the last row of a page.
type salesCursor struct {
	at          time.Time
	order, item string
}

func (c salesCursor) encode() string {
	return base64.RawURLEncoding.EncodeToString([]byte(c.at.UTC().Format(time.RFC3339Nano) + "|" + c.order + "|" + c.item))
}

func decodeSalesCursor(s string) (salesCursor, bool) {
	raw, err := base64.RawURLEncoding.DecodeString(s)
	if err != nil {
		return salesCursor{}, false
	}
	p := strings.Split(string(raw), "|")
	if len(p) != 3 || !uuidRe.MatchString(p[1]) || !uuidRe.MatchString(p[2]) {
		return salesCursor{}, false
	}
	at, err := time.Parse(time.RFC3339Nano, p[0])
	if err != nil {
		return salesCursor{}, false
	}
	return salesCursor{at: at, order: p[1], item: p[2]}, true
}

// salesReadTx runs fn in a READ ONLY, REPEATABLE READ transaction (one snapshot for the queries of a
// summary) under statement_timeout = timeout.
func (m *Module) salesReadTx(ctx context.Context, timeout string, fn func(pgx.Tx) error) error {
	tx, err := m.pool.BeginTx(ctx, pgx.TxOptions{IsoLevel: pgx.RepeatableRead, AccessMode: pgx.ReadOnly})
	if err != nil {
		return salesErr(ctx, err)
	}
	defer func() { _ = tx.Rollback(context.WithoutCancel(ctx)) }()
	if _, err := tx.Exec(ctx, `SELECT set_config('statement_timeout', $1, true)`, timeout); err != nil {
		return salesErr(ctx, err)
	}
	return salesErr(ctx, fn(tx))
}

// salesErr: a statement timeout (57014) is 503 REPORT_TIMEOUT, an overloaded / failing-over database 503
// SERVICE_UNAVAILABLE; anything else is returned as it is (500).
func salesErr(ctx context.Context, err error) error {
	var he *httpErr
	switch {
	case err == nil, errors.As(err, &he):
		return err
	case pgerr.Code(err) == "57014" && ctx.Err() == nil:
		return fail(503, "REPORT_TIMEOUT", "The report took too long: narrow the filters.", nil)
	case ctx.Err() == nil && pgerr.Unavailable(err):
		return fail(503, "SERVICE_UNAVAILABLE", "Temporarily unavailable, try again shortly.", nil)
	}
	return err
}

// querySales reads up to limit rows after cursor (nil: from the newest).
func querySales(ctx context.Context, tx pgx.Tx, f salesFilter, cur *salesCursor, limit int) (pgx.Rows, error) {
	where, args := f.where(nil)
	col := f.timeCol()
	if cur != nil {
		// the row comparison spans two tables (a join filter): col <= at is repeated alone so the scan of
		// orders can start at the cursor
		args = append(args, cur.at, cur.order, cur.item)
		n := len(args)
		where += fmt.Sprintf(" AND %s <= $%d AND (%s, o.id, oi.id) < ($%d, $%d::uuid, $%d::uuid)", col, n-2, col, n-2, n-1, n)
	}
	args = append(args, limit)
	return tx.Query(ctx, `SELECT `+salesCols+salesFrom+` WHERE `+where+
		fmt.Sprintf(` ORDER BY %s DESC, o.id DESC, oi.id DESC LIMIT $%d`, col, len(args)), args...)
}

func (m *Module) listSales(ctx context.Context, r *http.Request, _ string, _ map[string]any) (int, any, error) {
	q := r.URL.Query()
	f, issues := parseSalesFilter(q)
	limit := salesDefaultLimit
	if v := q.Get("limit"); v != "" {
		n, err := strconv.Atoi(v)
		if err != nil || n < 1 || n > SalesMaxLimit {
			issues = append(issues, fmt.Sprintf("limit: must be 1..%d", SalesMaxLimit))
		} else {
			limit = n
		}
	}
	var cur *salesCursor
	if v := q.Get("cursor"); v != "" {
		c, ok := decodeSalesCursor(v)
		if !ok {
			issues = append(issues, "cursor: invalid")
		}
		cur = &c
	}
	if len(issues) > 0 {
		return 0, nil, invalid(issues...)
	}
	items := []SaleRow{}
	err := m.salesReadTx(ctx, salesQueryTimeout, func(tx pgx.Tx) error {
		rows, err := querySales(ctx, tx, f, cur, limit+1)
		if err != nil {
			return err
		}
		items, err = pgx.CollectRows(rows, func(row pgx.CollectableRow) (SaleRow, error) { return scanSale(row) })
		return err
	})
	if err != nil {
		return 0, nil, err
	}
	var next *string
	if len(items) > limit {
		items = items[:limit]
		last := items[limit-1]
		at := last.CreatedAt
		if !f.byCreated() && last.PaidAt != nil {
			at = *last.PaidAt
		}
		c := salesCursor{at: at, order: last.OrderID, item: last.ItemID}.encode()
		next = &c
	}
	return http.StatusOK, map[string]any{"items": items, "nextCursor": next}, nil
}

// SalesTotals are sums over orders (never over item rows: an order's total would count once per ticket).
// GrossAmount is Σ orders.total_amount of the paid orders, GatewayAmount Σ amount of their paid attempts (what
// the gateway's statement shows; the two differ only if data is wrong), PaymentFeeAmount Σ
// orders.payment_fee_amount (the fee the buyer paid, part of the total), RefundedAmount Σ
// orders.refunded_amount, NetAmount = GrossAmount − RefundedAmount.
type SalesTotals struct {
	Orders           int64 `json:"orders"`     // orders matching the filter
	PaidOrders       int64 `json:"paidOrders"` // of them, ever paid
	TicketsSold      int64 `json:"ticketsSold"`
	TicketsRefunded  int64 `json:"ticketsRefunded"`
	GrossAmount      int64 `json:"grossAmount"`
	GatewayAmount    int64 `json:"gatewayAmount"`
	PaymentFeeAmount int64 `json:"paymentFeeAmount"`
	RefundedAmount   int64 `json:"refundedAmount"`
	NetAmount        int64 `json:"netAmount"`
}

func (t *SalesTotals) add(o SalesTotals) {
	t.Orders += o.Orders
	t.PaidOrders += o.PaidOrders
	t.TicketsSold += o.TicketsSold
	t.TicketsRefunded += o.TicketsRefunded
	t.GrossAmount += o.GrossAmount
	t.GatewayAmount += o.GatewayAmount
	t.PaymentFeeAmount += o.PaymentFeeAmount
	t.RefundedAmount += o.RefundedAmount
	t.NetAmount += o.NetAmount
}

// SalesByPayment is the totals of one (provider, method); both null = orders without a paid attempt.
type SalesByPayment struct {
	Provider *string `json:"provider"`
	Method   *string `json:"method"`
	SalesTotals
}

// SalesByTicketType is the tickets of the paid orders per ticket type; its amounts are the items' own
// (unit price, per-item discount / service fee / refund), NetAmount = unit − discount + service fee − refunded.
type SalesByTicketType struct {
	TicketTypeID     string     `json:"ticketTypeId"`
	TicketTypeName   string     `json:"ticketTypeName"`
	EventID          string     `json:"eventId"`
	EventTitle       *string    `json:"eventTitle"`
	ShowID           string     `json:"showId"`
	ShowName         *string    `json:"showName"`
	ShowStartsAt     *time.Time `json:"showStartsAt"`
	Tickets          int64      `json:"tickets"`
	TicketsRefunded  int64      `json:"ticketsRefunded"`
	UnitPriceAmount  int64      `json:"unitPriceAmount"`
	DiscountAmount   int64      `json:"discountAmount"`
	ServiceFeeAmount int64      `json:"serviceFeeAmount"`
	RefundedAmount   int64      `json:"refundedAmount"`
	NetAmount        int64      `json:"netAmount"`
}

// SalesSummary is GET /v1/admin/sales/summary.
type SalesSummary struct {
	Totals                SalesTotals         `json:"totals"`
	ByPayment             []SalesByPayment    `json:"byPayment"`
	ByTicketType          []SalesByTicketType `json:"byTicketType"`
	ByTicketTypeTruncated bool                `json:"byTicketTypeTruncated"`
}

func (m *Module) salesSummary(ctx context.Context, r *http.Request, _ string, _ map[string]any) (int, any, error) {
	f, issues := parseSalesFilter(r.URL.Query())
	if len(issues) > 0 {
		return 0, nil, invalid(issues...)
	}
	out := SalesSummary{ByPayment: []SalesByPayment{}, ByTicketType: []SalesByTicketType{}}
	err := m.salesReadTx(ctx, salesQueryTimeout, func(tx pgx.Tx) error {
		where, args := f.where(nil)
		// money: one row per order, grouped by its paid attempt (no join to the items: an order counts once)
		rows, err := tx.Query(ctx, `SELECT pa.provider::text, pa.method, count(*),
        count(*) FILTER (WHERE o.paid_at IS NOT NULL),
        COALESCE(sum(o.total_amount) FILTER (WHERE o.paid_at IS NOT NULL), 0)::bigint,
        COALESCE(sum(pa.amount) FILTER (WHERE o.paid_at IS NOT NULL), 0)::bigint,
        COALESCE(sum(o.payment_fee_amount) FILTER (WHERE o.paid_at IS NOT NULL), 0)::bigint,
        COALESCE(sum(o.refunded_amount), 0)::bigint
      FROM orders o LEFT JOIN payment_attempt pa ON pa.id = o.paid_attempt_id
      WHERE `+where+` GROUP BY pa.provider, pa.method ORDER BY pa.provider, pa.method`, args...)
		if err != nil {
			return err
		}
		out.ByPayment, err = pgx.CollectRows(rows, func(row pgx.CollectableRow) (SalesByPayment, error) {
			var g SalesByPayment
			err := row.Scan(&g.Provider, &g.Method, &g.Orders, &g.PaidOrders, &g.GrossAmount, &g.GatewayAmount, &g.PaymentFeeAmount,
				&g.RefundedAmount)
			g.NetAmount = g.GrossAmount - g.RefundedAmount
			return g, err
		})
		if err != nil {
			return err
		}
		// tickets: the items of the paid orders, counted per paid attempt group (only counts come from items)
		key := func(provider, method *string) [2]string {
			if provider == nil || method == nil {
				return [2]string{}
			}
			return [2]string{*provider, *method}
		}
		at := map[[2]string]int{}
		for i, g := range out.ByPayment {
			at[key(g.Provider, g.Method)] = i
		}
		rows, err = tx.Query(ctx, `SELECT pa.provider::text, pa.method, count(*), count(*) FILTER (WHERE oi.status = 'REFUNDED')
      FROM orders o JOIN order_item oi ON oi.order_id = o.id LEFT JOIN payment_attempt pa ON pa.id = o.paid_attempt_id
      WHERE `+where+` AND o.paid_at IS NOT NULL GROUP BY pa.provider, pa.method`, args...)
		if err != nil {
			return err
		}
		var provider, method *string
		var sold, refunded int64
		if _, err = pgx.ForEachRow(rows, []any{&provider, &method, &sold, &refunded}, func() error {
			if i, ok := at[key(provider, method)]; ok { // same snapshot: every group is there
				out.ByPayment[i].TicketsSold, out.ByPayment[i].TicketsRefunded = sold, refunded
			}
			return nil
		}); err != nil {
			return err
		}
		for _, g := range out.ByPayment {
			out.Totals.add(g.SalesTotals)
		}
		args = append(args, salesTypeGroupsMax+1)
		rows, err = tx.Query(ctx, `SELECT tt.id::text, tt.name, o.event_id::text, se.title, o.show_id::text, ss.name, ss.starts_at,
        count(*), count(*) FILTER (WHERE oi.status = 'REFUNDED'), sum(oi.unit_price)::bigint,
        sum(oi.discount_amount)::bigint, sum(oi.service_fee_amount)::bigint, sum(oi.refunded_amount)::bigint`+salesFrom+`
      WHERE `+where+` AND o.paid_at IS NOT NULL
      GROUP BY tt.id, tt.name, o.event_id, se.title, o.show_id, ss.name, ss.starts_at
      ORDER BY count(*) DESC, tt.id`+fmt.Sprintf(` LIMIT $%d`, len(args)), args...)
		if err != nil {
			return err
		}
		out.ByTicketType, err = pgx.CollectRows(rows, func(row pgx.CollectableRow) (SalesByTicketType, error) {
			var g SalesByTicketType
			err := row.Scan(&g.TicketTypeID, &g.TicketTypeName, &g.EventID, &g.EventTitle, &g.ShowID, &g.ShowName, &g.ShowStartsAt,
				&g.Tickets, &g.TicketsRefunded, &g.UnitPriceAmount, &g.DiscountAmount, &g.ServiceFeeAmount, &g.RefundedAmount)
			g.NetAmount = g.UnitPriceAmount - g.DiscountAmount + g.ServiceFeeAmount - g.RefundedAmount
			return g, err
		})
		return err
	})
	if err != nil {
		return 0, nil, err
	}
	if len(out.ByTicketType) > salesTypeGroupsMax {
		out.ByTicketType, out.ByTicketTypeTruncated = out.ByTicketType[:salesTypeGroupsMax], true
	}
	return http.StatusOK, out, nil
}

// ---------- CSV export ----------

// salesCSVTime is the time zone of the exported times (the operators' local time, offset written).
var salesCSVTime = time.FixedZone("ICT", 7*3600)

// csvCell guards a text cell: one starting with = + - @ (or a tab / CR, which some spreadsheets strip first)
// is prefixed by ' so it is never read as a formula (a phone number "+84…" becomes "'+84…").
func csvCell(s string) string {
	if s != "" && strings.ContainsRune("=+-@\t\r", rune(s[0])) {
		return "'" + s
	}
	return s
}

func csvStr(p *string) string {
	if p == nil {
		return ""
	}
	return csvCell(*p)
}

func csvTime(t *time.Time) string {
	if t == nil {
		return ""
	}
	return t.In(salesCSVTime).Format(time.RFC3339)
}

func csvInt(n int64) string { return strconv.FormatInt(n, 10) }

func csvIntp(n *int64) string {
	if n == nil {
		return ""
	}
	return csvInt(*n)
}

var salesCSVHeader = []string{"paid_at", "order_code", "order_status", "buyer_name", "buyer_email", "buyer_phone", "event", "show",
	"show_starts_at", "ticket_type", "seat", "item_status", "unit_price", "item_discount", "item_service_fee", "item_refunded",
	"provider", "method", "provider_txn_id", "provider_ref", "attempt_amount", "payment_fee", "order_total", "order_refunded",
	"order_created_at", "order_id", "item_id", "customer_id"}

func salesCSVRecord(s SaleRow) []string {
	return []string{csvTime(s.PaidAt), csvCell(s.OrderCode), s.OrderStatus, csvStr(s.BuyerName), csvStr(s.BuyerEmail),
		csvStr(s.BuyerPhone), csvStr(s.EventTitle), csvStr(s.ShowName), csvTime(s.ShowStartsAt), csvCell(s.TicketTypeName),
		csvStr(s.SeatLabel), s.ItemStatus, csvInt(s.UnitPrice), csvInt(s.DiscountAmount), csvInt(s.ServiceFeeAmount),
		csvInt(s.RefundedAmount), csvStr(s.Provider), csvStr(s.Method), csvStr(s.ProviderTxnID), csvStr(s.ProviderRef),
		csvIntp(s.AttemptAmount), csvIntp(s.PaymentFeeAmount), csvInt(s.OrderTotalAmount), csvInt(s.OrderRefundedAmount),
		csvTime(&s.CreatedAt), s.OrderID, s.ItemID, s.CustomerID}
}

// salesCSVTruncated is the first cell of the marker row written when the result grew past the cap between
// the count and the stream (the count normally refuses such an export before a byte is sent).
const salesCSVTruncated = "#TRUNCATED: more rows than the export limit, narrow the filters"

// exportSales streams the list as CSV: UTF-8 with a BOM, an attachment. The rows are counted first (up to
// the cap + 1): more than the cap is 422 EXPORT_TOO_LARGE, never a silently cut file. The export shows buyers'
// names, e-mails and phones, so it is written to audit_log (SALES_EXPORT, with the filter and the row count)
// before the first byte; without the audit row there is no export.
func (m *Module) exportSales(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	staff, err := m.staff.Verify(ctx, r.Header)
	if err != nil {
		api.RenderError(w, http.StatusUnauthorized, "UNAUTHENTICATED", "Staff authentication required.", nil)
		return
	}
	w.Header().Set("Cache-Control", "no-store")
	f, issues := parseSalesFilter(r.URL.Query())
	if len(issues) > 0 {
		m.render(w, invalid(issues...))
		return
	}
	limit := m.salesExportMax
	if limit <= 0 {
		limit = SalesExportMaxRows
	}
	var n int
	err = m.salesReadTx(ctx, salesQueryTimeout, func(tx pgx.Tx) error {
		where, args := f.where(nil)
		args = append(args, limit+1)
		return tx.QueryRow(ctx, `SELECT count(*) FROM (SELECT 1 FROM orders o JOIN order_item oi ON oi.order_id = o.id
        LEFT JOIN payment_attempt pa ON pa.id = o.paid_attempt_id WHERE `+where+fmt.Sprintf(` LIMIT $%d) x`, len(args)), args...).Scan(&n)
	})
	if err != nil {
		m.render(w, err)
		return
	}
	if n > limit {
		m.render(w, fail(422, "EXPORT_TOO_LARGE", "Too many rows to export: narrow the filters.", map[string]any{"maxRows": limit}))
		return
	}
	target := "sales"
	if f.eventID != "" {
		target = f.eventID
	}
	details, _ := json.Marshal(map[string]any{"filter": f.audit(), "rows": n})
	if _, err := m.pool.Exec(ctx, `INSERT INTO audit_log (id, actor, action, target, details) VALUES ($1, $2, $3, $4, $5)`,
		uuid.NewString(), staff, "SALES_EXPORT", target, string(details)); err != nil {
		m.render(w, salesErr(ctx, err))
		return
	}
	started := false
	err = m.salesReadTx(ctx, salesExportTimeout, func(tx pgx.Tx) error {
		rows, err := querySales(ctx, tx, f, nil, limit+1)
		if err != nil {
			return err
		}
		defer rows.Close()
		started = true
		w.Header().Set("Content-Type", "text/csv; charset=utf-8")
		w.Header().Set("Content-Disposition", `attachment; filename="sales-`+time.Now().In(salesCSVTime).Format("20060102-150405")+`.csv"`)
		w.WriteHeader(http.StatusOK)
		if _, err := w.Write([]byte("\xEF\xBB\xBF")); err != nil {
			return nil // the client is gone
		}
		cw := csv.NewWriter(w)
		_ = cw.Write(salesCSVHeader)
		written := 0
		for rows.Next() {
			if ctx.Err() != nil || cw.Error() != nil {
				return nil
			}
			if written == limit {
				_ = cw.Write([]string{salesCSVTruncated})
				break
			}
			s, err := scanSale(rows)
			if err != nil {
				return err
			}
			_ = cw.Write(salesCSVRecord(s))
			written++
		}
		cw.Flush()
		return rows.Err()
	})
	switch {
	case err == nil:
	case !started:
		m.render(w, err)
	case ctx.Err() == nil:
		// the status line is sent: the file is cut short, say so in the log (the client sees a short file)
		m.log.Error("sales export cut short", "err", err.Error())
	}
}
