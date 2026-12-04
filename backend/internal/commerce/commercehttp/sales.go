package commercehttp

import (
	"bytes"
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
	"unicode"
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
// statement. Only commerce's own tables (orders, order_item, payment_attempt, refund and its projections
// sale_event / sale_show / ticket_type).
//
//	GET /v1/admin/sales             one row per order item (= one ticket), newest first, keyset paged
//	GET /v1/admin/sales/summary     totals + by provider/method + by ticket type, the gateway's money outside
//	                                the orders (otherPayments) and the refunds of the period (refundsInPeriod)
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
// buyer's phone (0… / 84… / a bare 9-digit mobile are also tried as +84…), a gateway transaction id
// (provider_txn_id) or our reference at the gateway (provider_ref) of any attempt of the order. Each is one
// index lookup (commerce/00012 adds the two buyer indexes). Without a status, q also finds an order that was
// never paid when the transaction it names took money (a SUCCEEDED or AMOUNT_MISMATCH attempt: a late or
// duplicate payment, refunded); such rows are ordered by COALESCE(paid_at, created_at). When q names an
// attempt that is not the order's paid attempt, every row of the order carries it as matchedAttempt.
//
// The money of an order is the money of its paid attempt (orders.paid_attempt_id). What a gateway collected
// through any other attempt (payments.Apply: DUPLICATE_PAYMENT, LATE_PAYMENT, SALE_CANCELLED, AMOUNT_MISMATCH,
// all refunded) is in the summary's otherPayments, never in the order totals.
//
// Every query runs in a READ ONLY transaction under SET LOCAL statement_timeout (PgBouncer transaction mode:
// no session state); a timeout answers 503 REPORT_TIMEOUT. Reads are not audited; the export is.

const (
	salesDefaultLimit = 50
	// SalesMaxLimit is the largest page of GET /v1/admin/sales.
	SalesMaxLimit = 200
	// SalesExportMaxRows is the most rows export.csv writes; a larger result is refused (422 EXPORT_TOO_LARGE).
	SalesExportMaxRows = 50000
	// SalesExportConcurrency is how many exports one process builds at the same time: each holds its file in
	// memory (tens of MB at the row cap) and a pooled connection for up to salesExportTimeout, on the process
	// that also serves checkout and IPNs. One more is refused at once: 503 EXPORT_BUSY, Retry-After 10 s.
	SalesExportConcurrency = 2
	salesExportRetryAfter  = "10"
	// salesCSVRowBytes: the buffer of an export is allocated once from its row count (no doubling peak)
	salesCSVRowBytes = 450
	// salesTypeGroupsMax caps byTicketType of the summary (byTicketTypeTruncated says when it cut).
	salesTypeGroupsMax = 500

	salesQueryTimeout  = "10s"
	salesExportTimeout = "60s"

	// allProviders keeps the leading column of pa_provider_txn_uq / pa_provider_ref_uq usable without a provider
	allProviders = "ANY(enum_range(NULL::payment_provider))"
)

var (
	salesPaidStatuses   = map[string]bool{"PAID": true, "FULFILLED": true, "PARTIALLY_REFUNDED": true, "REFUNDED": true}
	salesUnpaidStatuses = map[string]bool{"PENDING_PAYMENT": true, "EXPIRED": true, "CANCELLED": true}
	salesProviders      = map[string]bool{"VNPAY": true, "MOMO": true, "ZALOPAY": true, "FREE": true, "OFFLINE": true, "MOCK": true}
	salesMethodRe       = regexp.MustCompile(`^[A-Za-z0-9_-]{1,40}$`)
	salesPhoneRe        = regexp.MustCompile(`^\+?[0-9]{8,15}$`)
	salesMobile9Re      = regexp.MustCompile(`^[35789][0-9]{8}$`)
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

// withUnpaidHits: no status asked and a q: the orders never paid whose attempt named by q took money are
// listed too (see the header).
func (f salesFilter) withUnpaidHits() bool { return f.status == "" && f.q != "" }

// timeCol is the sort time of the list, and what from / to filter.
func (f salesFilter) timeCol() string {
	switch {
	case f.byCreated():
		return "o.created_at"
	case f.withUnpaidHits():
		return "COALESCE(o.paid_at, o.created_at)" // q narrows to a few orders first: no index needed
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
		if !platform.ValidText(f.q) {
			issues = append(issues, "q: must not contain U+0000 or invalid UTF-8")
		} else if n := utf8.RuneCountInString(f.q); n < 3 || n > 100 {
			issues = append(issues, "q: length must be 3..100")
		}
	}
	return f, issues
}

// phoneVariants: the spellings of a phone number to look up (buyer_phone is stored as +84…): as typed
// (separators dropped), and a leading 0 or 84, or a bare 9-digit Vietnamese mobile (912345678), turned into
// +84…. nil when q is not a phone number.
func phoneVariants(q string) []string {
	p := strings.NewReplacer(" ", "", ".", "", "-", "", "(", "", ")", "").Replace(q)
	if !salesPhoneRe.MatchString(p) {
		return nil
	}
	out := []string{p}
	switch {
	case strings.HasPrefix(p, "+"):
	case strings.HasPrefix(p, "0"):
		out = append(out, "+84"+p[1:])
	case strings.HasPrefix(p, "84"):
		out = append(out, "+"+p)
	case salesMobile9Re.MatchString(p):
		out = append(out, "+84"+p)
	default:
		out = append(out, "+"+p)
	}
	return out
}

// sqlArgs numbers the parameters of a statement built in pieces.
type sqlArgs struct{ v []any }

func (a *sqlArgs) add(v any) string {
	a.v = append(a.v, v)
	return "$" + strconv.Itoa(len(a.v))
}

// qHits is the ids of the orders q names: each branch is one index lookup (orders_code_key,
// orders_buyer_email, orders_buyer_phone, pa_provider_txn_uq, pa_provider_ref_uq).
func (f salesFilter) qHits(a *sqlArgs) string {
	raw, code, email := a.add(f.q), a.add(strings.ToUpper(f.q)), a.add(strings.ToLower(f.q))
	hits := `SELECT id FROM orders WHERE code = ` + code + `
        UNION ALL SELECT id FROM orders WHERE buyer_email IS NOT NULL AND lower(buyer_email) = ` + email + `
        UNION ALL SELECT order_id FROM payment_attempt WHERE provider = ` + allProviders + ` AND provider_txn_id = ` + raw + `
        UNION ALL SELECT order_id FROM payment_attempt WHERE provider = ` + allProviders + ` AND provider_ref = ` + raw
	if phones := phoneVariants(f.q); phones != nil {
		hits += `
        UNION ALL SELECT id FROM orders WHERE buyer_phone IS NOT NULL AND buyer_phone = ANY(` + a.add(phones) + `::text[])`
	}
	return hits
}

// where is the filter as SQL on o (orders) and pa (the order's paid attempt, LEFT JOINed).
func (f salesFilter) where(a *sqlArgs) string {
	var conds []string
	switch {
	case f.byCreated():
		conds = append(conds, "o.status = "+a.add(f.status)+"::order_status")
	case f.withUnpaidHits():
		raw := a.add(f.q)
		conds = append(conds, `(o.paid_at IS NOT NULL OR o.id IN (
        SELECT order_id FROM payment_attempt WHERE provider = `+allProviders+` AND provider_txn_id = `+raw+`
           AND status IN ('SUCCEEDED', 'AMOUNT_MISMATCH')
        UNION ALL SELECT order_id FROM payment_attempt WHERE provider = `+allProviders+` AND provider_ref = `+raw+`
           AND status IN ('SUCCEEDED', 'AMOUNT_MISMATCH')))`)
	default:
		conds = append(conds, "o.paid_at IS NOT NULL")
		if f.status != "" {
			conds = append(conds, "o.status = "+a.add(f.status)+"::order_status")
		}
	}
	conds = append(conds, f.scope(a, "pa", f.timeCol())...)
	return strings.Join(conds, " AND ")
}

// scope is the part of the filter that also applies to rows that are not orders (other attempts, refunds):
// event / show on o, provider / method on the attempt alias att, from / to on timeExpr, q on o.
func (f salesFilter) scope(a *sqlArgs, att, timeExpr string) []string {
	var conds []string
	if f.eventID != "" {
		conds = append(conds, "o.event_id = "+a.add(f.eventID)+"::uuid")
	}
	if f.showID != "" {
		conds = append(conds, "o.show_id = "+a.add(f.showID)+"::uuid")
	}
	if f.provider != "" {
		conds = append(conds, att+".provider = "+a.add(f.provider)+"::payment_provider")
	}
	if f.method != "" {
		conds = append(conds, att+".method = "+a.add(f.method))
	}
	if timeExpr != "" {
		conds = append(conds, f.period(a, timeExpr)...)
	}
	if f.q != "" {
		conds = append(conds, "o.id IN ("+f.qHits(a)+")")
	}
	return conds
}

// period is from ≤ expr < to.
func (f salesFilter) period(a *sqlArgs, expr string) []string {
	var conds []string
	if f.from != nil {
		conds = append(conds, expr+" >= "+a.add(*f.from))
	}
	if f.to != nil {
		conds = append(conds, expr+" < "+a.add(*f.to))
	}
	return conds
}

// MatchedAttempt is the attempt q named when it is not the order's paid attempt (a duplicate / late payment,
// refunded by payments.Apply): its money is not the order's.
type MatchedAttempt struct {
	Provider      string  `json:"provider"`
	ProviderRef   string  `json:"providerRef"`
	ProviderTxnID *string `json:"providerTxnId"`
	Status        string  `json:"status"`
	Amount        int64   `json:"amount"`
	IsPaidAttempt bool    `json:"isPaidAttempt"` // always false: the paid attempt is the row's own provider* fields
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
	Provider            *string `json:"provider"`
	Method              *string `json:"method"`
	ProviderRef         *string `json:"providerRef"`
	ProviderTxnID       *string `json:"providerTxnId"`
	AttemptAmount       *int64  `json:"attemptAmount"`
	PaymentFeeAmount    *int64  `json:"paymentFeeAmount"`    // the fee the buyer paid
	ProviderFeeEstimate *int64  `json:"providerFeeEstimate"` // our estimate of what the gateway charges us
	// order-level amounts: the same on every item row of the order (never sum them over rows)
	OrderTotalAmount    int64 `json:"orderTotalAmount"`
	OrderRefundedAmount int64 `json:"orderRefundedAmount"`
	// MatchedAttempt: q named another attempt of this order than the paid one; null otherwise
	MatchedAttempt *MatchedAttempt `json:"matchedAttempt"`
}

const salesCols = `oi.id::text, oi.status, o.id::text, o.code, o.status::text, o.event_id::text, se.title, o.show_id::text,
    ss.name, ss.starts_at, oi.ticket_type_id::text, tt.name, oi.seat_label, oi.unit_price, oi.discount_amount,
    oi.service_fee_amount, oi.refunded_amount, o.buyer_name, o.buyer_email, o.buyer_phone, o.customer_id::text,
    o.created_at, o.paid_at, pa.provider::text, pa.method, pa.provider_ref, pa.provider_txn_id, pa.amount,
    pa.payment_fee_amount, pa.provider_fee_estimate, o.total_amount, o.refunded_amount`

const salesFrom = ` FROM orders o
    JOIN order_item oi ON oi.order_id = o.id
    JOIN ticket_type tt ON tt.id = oi.ticket_type_id
    LEFT JOIN payment_attempt pa ON pa.id = o.paid_attempt_id
    LEFT JOIN sale_event se ON se.id = o.event_id
    LEFT JOIN sale_show ss ON ss.id = o.show_id`

func scanSale(rows pgx.Row) (SaleRow, error) {
	var s SaleRow
	var mProvider, mRef, mTxn, mStatus *string
	var mAmount *int64
	err := rows.Scan(&s.ItemID, &s.ItemStatus, &s.OrderID, &s.OrderCode, &s.OrderStatus, &s.EventID, &s.EventTitle, &s.ShowID,
		&s.ShowName, &s.ShowStartsAt, &s.TicketTypeID, &s.TicketTypeName, &s.SeatLabel, &s.UnitPrice, &s.DiscountAmount,
		&s.ServiceFeeAmount, &s.RefundedAmount, &s.BuyerName, &s.BuyerEmail, &s.BuyerPhone, &s.CustomerID,
		&s.CreatedAt, &s.PaidAt, &s.Provider, &s.Method, &s.ProviderRef, &s.ProviderTxnID, &s.AttemptAmount,
		&s.PaymentFeeAmount, &s.ProviderFeeEstimate, &s.OrderTotalAmount, &s.OrderRefundedAmount,
		&mProvider, &mRef, &mTxn, &mStatus, &mAmount)
	if err == nil && mProvider != nil && mRef != nil && mStatus != nil && mAmount != nil {
		s.MatchedAttempt = &MatchedAttempt{Provider: *mProvider, ProviderRef: *mRef, ProviderTxnID: mTxn, Status: *mStatus, Amount: *mAmount}
	}
	return s, err
}

// sortTime is the row's value of the filter's timeCol.
func (f salesFilter) sortTime(s SaleRow) time.Time {
	if !f.byCreated() && s.PaidAt != nil {
		return *s.PaidAt
	}
	return s.CreatedAt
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
	a := &sqlArgs{}
	// the attempt q names, when it is not the paid one (pa_order: the few attempts of this order)
	match, matchCols := "", ", NULL::text, NULL::text, NULL::text, NULL::text, NULL::bigint"
	if f.q != "" {
		raw := a.add(f.q)
		matchCols = ", ma.provider, ma.provider_ref, ma.provider_txn_id, ma.status, ma.amount"
		match = `
    LEFT JOIN LATERAL (SELECT m.provider::text AS provider, m.provider_ref, m.provider_txn_id, m.status::text AS status, m.amount
                         FROM payment_attempt m
                        WHERE m.order_id = o.id AND (m.provider_txn_id = ` + raw + ` OR m.provider_ref = ` + raw + `)
                          AND m.id IS DISTINCT FROM o.paid_attempt_id
                        ORDER BY m.seq LIMIT 1) ma ON true`
	}
	where := f.where(a)
	col := f.timeCol()
	if cur != nil {
		// the row comparison spans two tables (a join filter): col <= at is repeated alone so the scan of
		// orders can start at the cursor
		at := a.add(cur.at)
		where += fmt.Sprintf(" AND %s <= %s AND (%s, o.id, oi.id) < (%s, %s::uuid, %s::uuid)", col, at, col, at, a.add(cur.order), a.add(cur.item))
	}
	return tx.Query(ctx, `SELECT `+salesCols+matchCols+salesFrom+match+` WHERE `+where+
		` ORDER BY `+col+` DESC, o.id DESC, oi.id DESC LIMIT `+a.add(limit), a.v...)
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
		c := salesCursor{at: f.sortTime(last), order: last.OrderID, item: last.ItemID}.encode()
		next = &c
	}
	return http.StatusOK, map[string]any{"items": items, "nextCursor": next}, nil
}

// SalesTotals are sums over orders (never over item rows: an order's total would count once per ticket).
// GrossAmount is Σ orders.total_amount of the paid orders; GatewayAmount Σ amount of the payment attempts
// recorded as paying those orders (orders.paid_attempt_id) — not the gateway's whole statement: what it
// collected through other attempts is SalesSummary.OtherPayments. PaymentFeeAmount is Σ
// orders.payment_fee_amount (the fee the buyer paid, part of the total); ProviderFeeEstimateAmount Σ
// provider_fee_estimate of those attempts (our estimate of the gateway's own fee, 0 while the method config
// has no fee). RefundedAmount is Σ orders.refunded_amount of the orders of the filter, whenever the refund
// happened (SalesSummary.RefundsInPeriod is by refund date). NetAmount = GrossAmount − RefundedAmount.
type SalesTotals struct {
	Orders                    int64 `json:"orders"`     // orders matching the filter
	PaidOrders                int64 `json:"paidOrders"` // of them, ever paid
	TicketsSold               int64 `json:"ticketsSold"`
	TicketsRefunded           int64 `json:"ticketsRefunded"`
	GrossAmount               int64 `json:"grossAmount"`
	GatewayAmount             int64 `json:"gatewayAmount"`
	PaymentFeeAmount          int64 `json:"paymentFeeAmount"`
	ProviderFeeEstimateAmount int64 `json:"providerFeeEstimateAmount"`
	RefundedAmount            int64 `json:"refundedAmount"`
	NetAmount                 int64 `json:"netAmount"`
}

func (t *SalesTotals) add(o SalesTotals) {
	t.Orders += o.Orders
	t.PaidOrders += o.PaidOrders
	t.TicketsSold += o.TicketsSold
	t.TicketsRefunded += o.TicketsRefunded
	t.GrossAmount += o.GrossAmount
	t.GatewayAmount += o.GatewayAmount
	t.PaymentFeeAmount += o.PaymentFeeAmount
	t.ProviderFeeEstimateAmount += o.ProviderFeeEstimateAmount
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

// OtherPayments is the money a gateway collected through attempts that are NOT their order's paid attempt:
// SUCCEEDED ones (a duplicate payment of a paid order, a late payment of an expired / cancelled order, a
// payment after the sale was cancelled) and AMOUNT_MISMATCH ones (MismatchReceivedAmount = what was received,
// from the refund payments.Apply requested for it). payments.Apply refunds all of them: Refunds* are the
// refund rows of those attempts by status (completed = SUCCEEDED, rejected = REJECTED, open = any other).
// from / to are on the attempt's succeeded_at; an AMOUNT_MISMATCH attempt has none and is dated by the
// created_at of its AMOUNT_MISMATCH refund (written in the transaction that recorded the mismatch; the
// attempt's updated_at moves with later updates and is only the fallback when nothing was received, so no
// refund exists). status is not applied.
type OtherPayments struct {
	Attempts               int64 `json:"attempts"`
	Amount                 int64 `json:"amount"`
	MismatchAttempts       int64 `json:"mismatchAttempts"`
	MismatchReceivedAmount int64 `json:"mismatchReceivedAmount"`
	RefundsCompleted       int64 `json:"refundsCompleted"`
	RefundsCompletedAmount int64 `json:"refundsCompletedAmount"`
	RefundsOpen            int64 `json:"refundsOpen"`
	RefundsOpenAmount      int64 `json:"refundsOpenAmount"`
	RefundsRejected        int64 `json:"refundsRejected"`
	RefundsRejectedAmount  int64 `json:"refundsRejectedAmount"`
}

func (t *OtherPayments) add(o OtherPayments) {
	t.Attempts += o.Attempts
	t.Amount += o.Amount
	t.MismatchAttempts += o.MismatchAttempts
	t.MismatchReceivedAmount += o.MismatchReceivedAmount
	t.RefundsCompleted += o.RefundsCompleted
	t.RefundsCompletedAmount += o.RefundsCompletedAmount
	t.RefundsOpen += o.RefundsOpen
	t.RefundsOpenAmount += o.RefundsOpenAmount
	t.RefundsRejected += o.RefundsRejected
	t.RefundsRejectedAmount += o.RefundsRejectedAmount
}

// OtherPaymentsByProvider is OtherPayments of one gateway.
type OtherPaymentsByProvider struct {
	Provider string `json:"provider"`
	OtherPayments
}

// OtherPaymentsBlock is the summary's otherPayments.
type OtherPaymentsBlock struct {
	Totals     OtherPayments             `json:"totals"`
	ByProvider []OtherPaymentsByProvider `json:"byProvider"`
}

// RefundCount is a number of refund rows and their amount.
type RefundCount struct {
	Count  int64 `json:"count"`
	Amount int64 `json:"amount"`
}

// RefundsInPeriod is the refunds (the refund table, every kind) by their own date, whatever the payment date
// of their order: Completed = SUCCEEDED refunds whose completed_at is in from / to; Open = refunds not
// completed and not rejected, created in from / to. Same event / show / provider / method / q; status is not
// applied.
type RefundsInPeriod struct {
	Completed RefundCount `json:"completed"`
	Open      RefundCount `json:"open"`
}

// SalesSummary is GET /v1/admin/sales/summary. GatewayCollectedAmount = totals.gatewayAmount +
// otherPayments.totals.amount + otherPayments.totals.mismatchReceivedAmount.
type SalesSummary struct {
	Totals                 SalesTotals         `json:"totals"`
	ByPayment              []SalesByPayment    `json:"byPayment"`
	ByTicketType           []SalesByTicketType `json:"byTicketType"`
	ByTicketTypeTruncated  bool                `json:"byTicketTypeTruncated"`
	OtherPayments          OtherPaymentsBlock  `json:"otherPayments"`
	GatewayCollectedAmount int64               `json:"gatewayCollectedAmount"`
	RefundsInPeriod        RefundsInPeriod     `json:"refundsInPeriod"`
}

func (m *Module) salesSummary(ctx context.Context, r *http.Request, _ string, _ map[string]any) (int, any, error) {
	f, issues := parseSalesFilter(r.URL.Query())
	if len(issues) > 0 {
		return 0, nil, invalid(issues...)
	}
	out := SalesSummary{ByPayment: []SalesByPayment{}, ByTicketType: []SalesByTicketType{},
		OtherPayments: OtherPaymentsBlock{ByProvider: []OtherPaymentsByProvider{}}}
	err := m.salesReadTx(ctx, salesQueryTimeout, func(tx pgx.Tx) error {
		a := &sqlArgs{}
		where := f.where(a)
		// money: one row per order, grouped by its paid attempt (no join to the items: an order counts once)
		rows, err := tx.Query(ctx, `SELECT pa.provider::text, pa.method, count(*),
        count(*) FILTER (WHERE o.paid_at IS NOT NULL),
        COALESCE(sum(o.total_amount) FILTER (WHERE o.paid_at IS NOT NULL), 0)::bigint,
        COALESCE(sum(pa.amount) FILTER (WHERE o.paid_at IS NOT NULL), 0)::bigint,
        COALESCE(sum(o.payment_fee_amount) FILTER (WHERE o.paid_at IS NOT NULL), 0)::bigint,
        COALESCE(sum(pa.provider_fee_estimate) FILTER (WHERE o.paid_at IS NOT NULL), 0)::bigint,
        COALESCE(sum(o.refunded_amount), 0)::bigint
      FROM orders o LEFT JOIN payment_attempt pa ON pa.id = o.paid_attempt_id
      WHERE `+where+` GROUP BY pa.provider, pa.method ORDER BY pa.provider, pa.method`, a.v...)
		if err != nil {
			return err
		}
		out.ByPayment, err = pgx.CollectRows(rows, func(row pgx.CollectableRow) (SalesByPayment, error) {
			var g SalesByPayment
			err := row.Scan(&g.Provider, &g.Method, &g.Orders, &g.PaidOrders, &g.GrossAmount, &g.GatewayAmount, &g.PaymentFeeAmount,
				&g.ProviderFeeEstimateAmount, &g.RefundedAmount)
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
      WHERE `+where+` AND o.paid_at IS NOT NULL GROUP BY pa.provider, pa.method`, a.v...)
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
		typeArgs := &sqlArgs{v: append([]any(nil), a.v...)}
		rows, err = tx.Query(ctx, `SELECT tt.id::text, tt.name, o.event_id::text, se.title, o.show_id::text, ss.name, ss.starts_at,
        count(*), count(*) FILTER (WHERE oi.status = 'REFUNDED'), sum(oi.unit_price)::bigint,
        sum(oi.discount_amount)::bigint, sum(oi.service_fee_amount)::bigint, sum(oi.refunded_amount)::bigint`+salesFrom+`
      WHERE `+where+` AND o.paid_at IS NOT NULL
      GROUP BY tt.id, tt.name, o.event_id, se.title, o.show_id, ss.name, ss.starts_at
      ORDER BY count(*) DESC, tt.id LIMIT `+typeArgs.add(salesTypeGroupsMax+1), typeArgs.v...)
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
		if err != nil {
			return err
		}
		if out.OtherPayments, err = otherPayments(ctx, tx, f); err != nil {
			return err
		}
		out.RefundsInPeriod, err = refundsInPeriod(ctx, tx, f)
		return err
	})
	if err != nil {
		return 0, nil, err
	}
	if len(out.ByTicketType) > salesTypeGroupsMax {
		out.ByTicketType, out.ByTicketTypeTruncated = out.ByTicketType[:salesTypeGroupsMax], true
	}
	o := out.OtherPayments.Totals
	out.GatewayCollectedAmount = out.Totals.GatewayAmount + o.Amount + o.MismatchReceivedAmount
	return http.StatusOK, out, nil
}

// otherPayments: see OtherPayments. One pass over the attempts that took money (no index names "not the paid
// attempt": a scan of payment_attempt joined to its orders, as the summary's own pass over the orders), their
// refunds aggregated once per attempt.
func otherPayments(ctx context.Context, tx pgx.Tx, f salesFilter) (OtherPaymentsBlock, error) {
	out := OtherPaymentsBlock{ByProvider: []OtherPaymentsByProvider{}}
	a := &sqlArgs{}
	conds := append([]string{"pa.status IN ('SUCCEEDED', 'AMOUNT_MISMATCH')", "pa.id IS DISTINCT FROM o.paid_attempt_id"},
		f.scope(a, "pa", "COALESCE(pa.succeeded_at, rf.mismatch_at, pa.updated_at)")...)
	rows, err := tx.Query(ctx, `SELECT pa.provider::text,
      count(*) FILTER (WHERE pa.status = 'SUCCEEDED'),
      COALESCE(sum(pa.amount) FILTER (WHERE pa.status = 'SUCCEEDED'), 0)::bigint,
      count(*) FILTER (WHERE pa.status = 'AMOUNT_MISMATCH'),
      COALESCE(sum(rf.mismatch_amount) FILTER (WHERE pa.status = 'AMOUNT_MISMATCH'), 0)::bigint,
      COALESCE(sum(rf.n_done), 0)::bigint, COALESCE(sum(rf.amt_done), 0)::bigint,
      COALESCE(sum(rf.n_open), 0)::bigint, COALESCE(sum(rf.amt_open), 0)::bigint,
      COALESCE(sum(rf.n_rejected), 0)::bigint, COALESCE(sum(rf.amt_rejected), 0)::bigint
    FROM payment_attempt pa JOIN orders o ON o.id = pa.order_id
    LEFT JOIN (SELECT payment_attempt_id,
          count(*) FILTER (WHERE status = 'SUCCEEDED') AS n_done, sum(amount) FILTER (WHERE status = 'SUCCEEDED') AS amt_done,
          count(*) FILTER (WHERE status NOT IN ('SUCCEEDED', 'REJECTED')) AS n_open,
          sum(amount) FILTER (WHERE status NOT IN ('SUCCEEDED', 'REJECTED')) AS amt_open,
          count(*) FILTER (WHERE status = 'REJECTED') AS n_rejected, sum(amount) FILTER (WHERE status = 'REJECTED') AS amt_rejected,
          max(amount) FILTER (WHERE kind = 'AMOUNT_MISMATCH') AS mismatch_amount,
          min(created_at) FILTER (WHERE kind = 'AMOUNT_MISMATCH') AS mismatch_at
        FROM refund GROUP BY payment_attempt_id) rf ON rf.payment_attempt_id = pa.id
    WHERE `+strings.Join(conds, " AND ")+` GROUP BY pa.provider ORDER BY pa.provider`, a.v...)
	if err != nil {
		return out, err
	}
	out.ByProvider, err = pgx.CollectRows(rows, func(row pgx.CollectableRow) (OtherPaymentsByProvider, error) {
		var g OtherPaymentsByProvider
		return g, row.Scan(&g.Provider, &g.Attempts, &g.Amount, &g.MismatchAttempts, &g.MismatchReceivedAmount, &g.RefundsCompleted,
			&g.RefundsCompletedAmount, &g.RefundsOpen, &g.RefundsOpenAmount, &g.RefundsRejected, &g.RefundsRejectedAmount)
	})
	for _, g := range out.ByProvider {
		out.Totals.add(g.OtherPayments)
	}
	return out, err
}

// refundsInPeriod: see RefundsInPeriod.
func refundsInPeriod(ctx context.Context, tx pgx.Tx, f salesFilter) (RefundsInPeriod, error) {
	var out RefundsInPeriod
	a := &sqlArgs{}
	conds := f.scope(a, "pa", "")
	done := strings.Join(append([]string{"r.status = 'SUCCEEDED'"}, f.period(a, "COALESCE(r.completed_at, r.updated_at)")...), " AND ")
	open := strings.Join(append([]string{"r.status NOT IN ('SUCCEEDED', 'REJECTED')"}, f.period(a, "r.created_at")...), " AND ")
	conds = append(conds, "(("+done+") OR ("+open+"))")
	err := tx.QueryRow(ctx, `SELECT count(*) FILTER (WHERE `+done+`), COALESCE(sum(r.amount) FILTER (WHERE `+done+`), 0)::bigint,
      count(*) FILTER (WHERE `+open+`), COALESCE(sum(r.amount) FILTER (WHERE `+open+`), 0)::bigint
    FROM refund r JOIN orders o ON o.id = r.order_id JOIN payment_attempt pa ON pa.id = r.payment_attempt_id
    WHERE `+strings.Join(conds, " AND "), a.v...).Scan(&out.Completed.Count, &out.Completed.Amount, &out.Open.Count, &out.Open.Amount)
	return out, err
}

// ---------- CSV export ----------

// salesCSVTime is the time zone of the exported times (the operators' local time, offset written).
var salesCSVTime = time.FixedZone("ICT", 7*3600)

// csvCell guards a text cell against CSV / formula injection: when its first character after any leading
// white space or control characters (spreadsheets strip them) is = + - @, or the full-width form of one
// (U+FF1D, U+FF0B, U+FF0D, U+FF20: some spreadsheets fold them), the cell is prefixed by ' so it is never read
// as a formula (a phone number "+84…" becomes "'+84…").
func csvCell(s string) string {
	for _, r := range s {
		if unicode.IsSpace(r) || unicode.IsControl(r) {
			continue
		}
		switch r {
		case '=', '+', '-', '@', '＝', '＋', '－', '＠':
			return "'" + s
		}
		break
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
	"provider", "method", "provider_txn_id", "provider_ref", "attempt_amount", "payment_fee", "provider_fee_estimate", "order_total",
	"order_refunded", "order_created_at", "order_id", "item_id", "customer_id",
	"matched_other_attempt_txn_id", "matched_other_attempt_ref", "matched_other_attempt_status", "matched_other_attempt_amount"}

func salesCSVRecord(s SaleRow) []string {
	rec := []string{csvTime(s.PaidAt), csvCell(s.OrderCode), s.OrderStatus, csvStr(s.BuyerName), csvStr(s.BuyerEmail),
		csvStr(s.BuyerPhone), csvStr(s.EventTitle), csvStr(s.ShowName), csvTime(s.ShowStartsAt), csvCell(s.TicketTypeName),
		csvStr(s.SeatLabel), s.ItemStatus, csvInt(s.UnitPrice), csvInt(s.DiscountAmount), csvInt(s.ServiceFeeAmount),
		csvInt(s.RefundedAmount), csvStr(s.Provider), csvStr(s.Method), csvStr(s.ProviderTxnID), csvStr(s.ProviderRef),
		csvIntp(s.AttemptAmount), csvIntp(s.PaymentFeeAmount), csvIntp(s.ProviderFeeEstimate), csvInt(s.OrderTotalAmount),
		csvInt(s.OrderRefundedAmount), csvTime(&s.CreatedAt), s.OrderID, s.ItemID, s.CustomerID}
	if m := s.MatchedAttempt; m != nil {
		return append(rec, csvStr(m.ProviderTxnID), csvCell(m.ProviderRef), m.Status, csvInt(m.Amount))
	}
	return append(rec, "", "", "", "")
}

func exportTooLarge(limit int) *httpErr {
	return fail(422, "EXPORT_TOO_LARGE", "Too many rows to export: narrow the filters.", map[string]any{"maxRows": limit})
}

// buildSalesCSV is the whole file in memory (≤ limit rows, about 300 bytes each): it is sent only when it
// is complete. More rows than limit is EXPORT_TOO_LARGE.
func (m *Module) buildSalesCSV(ctx context.Context, tx pgx.Tx, f salesFilter, limit, expect int) (*bytes.Buffer, int, error) {
	rows, err := querySales(ctx, tx, f, nil, limit+1)
	if err != nil {
		return nil, 0, err
	}
	defer rows.Close()
	buf := &bytes.Buffer{}
	buf.Grow((min(max(expect, 0), limit) + 2) * salesCSVRowBytes) // expect: the count taken just before
	buf.WriteString("\xEF\xBB\xBF")
	cw := csv.NewWriter(buf)
	_ = cw.Write(salesCSVHeader)
	n := 0
	for rows.Next() {
		if n == limit {
			return nil, 0, exportTooLarge(limit)
		}
		s, err := scanSale(rows)
		if err == nil && m.salesExportRow != nil {
			err = m.salesExportRow(n)
		}
		if err != nil {
			return nil, 0, err
		}
		_ = cw.Write(salesCSVRecord(s))
		n++
	}
	if err := rows.Err(); err != nil {
		return nil, 0, err
	}
	cw.Flush()
	return buf, n, cw.Error()
}

// exportSales answers the list as CSV: UTF-8 with a BOM, an attachment. Nothing is sent until the whole file
// is built: a refusal (more than the cap: 422 EXPORT_TOO_LARGE, counted first so a huge result is refused
// cheaply), a timeout or any query error is a JSON error, never a short file with a 200. The export shows
// buyers' names, e-mails and phones, so it is written to audit_log (SALES_EXPORT, with the filter and the row
// count) once the file is built and before its first byte; without the audit row there is no export. Exports
// are limited to SalesExportConcurrency at a time per process (503 EXPORT_BUSY).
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
	// at most SalesExportConcurrency exports at once in this process; never queued (a waiting request would
	// hold its connection and pile up): the next one is told to come back
	select {
	case m.salesExports <- struct{}{}:
		defer func() { <-m.salesExports }() // every path out, a panic too
	default:
		w.Header().Set("Retry-After", salesExportRetryAfter)
		m.render(w, fail(503, "EXPORT_BUSY", "Other exports are running: try again shortly.", map[string]any{"retryAfter": 10}))
		return
	}
	limit := m.salesExportMax
	if limit <= 0 {
		limit = SalesExportMaxRows
	}
	var n int
	err = m.salesReadTx(ctx, salesQueryTimeout, func(tx pgx.Tx) error {
		a := &sqlArgs{}
		where := f.where(a)
		return tx.QueryRow(ctx, `SELECT count(*) FROM (SELECT 1 FROM orders o JOIN order_item oi ON oi.order_id = o.id
        LEFT JOIN payment_attempt pa ON pa.id = o.paid_attempt_id WHERE `+where+` LIMIT `+a.add(limit+1)+`) x`, a.v...).Scan(&n)
	})
	if err == nil && n > limit {
		err = exportTooLarge(limit)
	}
	if err != nil {
		m.render(w, err)
		return
	}
	var file *bytes.Buffer
	err = m.salesReadTx(ctx, salesExportTimeout, func(tx pgx.Tx) error {
		var err error
		file, n, err = m.buildSalesCSV(ctx, tx, f, limit, n)
		return err
	})
	if err != nil {
		m.render(w, err)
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
	w.Header().Set("Content-Type", "text/csv; charset=utf-8")
	w.Header().Set("Content-Disposition", `attachment; filename="sales-`+time.Now().In(salesCSVTime).Format("20060102-150405")+`.csv"`)
	w.Header().Set("Content-Length", strconv.Itoa(file.Len()))
	w.WriteHeader(http.StatusOK)
	_, _ = w.Write(file.Bytes()) // a short write (the client went away) fails its download: Content-Length says so
}
