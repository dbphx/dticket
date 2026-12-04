//go:build int

package commercehttp

import (
	"encoding/csv"
	"fmt"
	"log/slog"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"
	"time"

	"github.com/go-chi/chi/v5"
	"github.com/google/uuid"
	"github.com/stretchr/testify/require"

	"github.com/dticket/backend/internal/wr/adapters"
)

type saleSeed struct {
	eventA, eventB, showA, showB string
	vip, std, ga                 string
	o1, o2, o3, o4, o5           string
	t0                           time.Time
}

type seedItem struct {
	tt       string
	seat     any
	price    int64
	refunded int64
	status   string
}

// seedOrder inserts an order with its items; provider "" = no paid attempt. paidAgo nil = never paid.
func (e *env) seedOrder(t *testing.T, s *saleSeed, code, event, show, status string, paidAgo *time.Duration, fee, refunded int64,
	buyer [3]string, provider, method, ref, txn string, items ...seedItem) string {
	t.Helper()
	id := uuid.NewString()
	var subtotal int64
	for _, it := range items {
		subtotal += it.price
	}
	var paidAt any
	if paidAgo != nil {
		paidAt = s.t0.Add(-*paidAgo)
	}
	e.exec(t, `INSERT INTO orders (id, code, customer_id, event_id, show_id, status, subtotal_amount, payment_fee_amount,
        total_amount, refunded_amount, pricing_snapshot, buyer_name, buyer_email, buyer_phone, paid_at, created_at)
      VALUES ($1, $2, $3, $4, $5, $6::order_status, $7::bigint, $8::bigint, $7::bigint + $8::bigint, $9, '{}', $10, $11, $12, $13, $14)`,
		id, code, uuid.NewString(), event, show, status, subtotal, fee, refunded, buyer[0], buyer[1], buyer[2], paidAt,
		s.t0.Add(-24*time.Hour))
	for _, it := range items {
		st := it.status
		if st == "" {
			st = "ACTIVE"
		}
		e.exec(t, `INSERT INTO order_item (order_id, ticket_type_id, seat_label, unit_price, refunded_amount, status)
          VALUES ($1, $2, $3, $4, $5, $6)`, id, it.tt, it.seat, it.price, it.refunded, st)
	}
	if ref != "" {
		aid := uuid.NewString()
		ast := "FAILED"
		if provider != "" && paidAgo != nil {
			ast = "SUCCEEDED"
		}
		p := provider
		if p == "" {
			p = "VNPAY"
		}
		var txnID any
		if txn != "" {
			txnID = txn
		}
		e.exec(t, `INSERT INTO payment_attempt (id, order_id, seq, provider, method, provider_ref, provider_txn_id, amount,
            payment_fee_amount, pricing_snapshot, status)
          VALUES ($1, $2, 1, $3::payment_provider, $4, $5, $6, $7, $8, '{}', $9::attempt_status)`,
			aid, id, p, method, ref, txnID, subtotal+fee, fee, ast)
		if ast == "SUCCEEDED" {
			e.exec(t, `UPDATE orders SET paid_attempt_id = $2 WHERE id = $1`, id, aid)
		}
	}
	return id
}

func seedSales(t *testing.T, e *env) *saleSeed {
	t.Helper()
	s := &saleSeed{eventA: uuid.NewString(), eventB: uuid.NewString(), showA: uuid.NewString(), showB: uuid.NewString(),
		t0: time.Now().UTC().Truncate(time.Second)}
	e.exec(t, `INSERT INTO sale_event (id, status, title, version) VALUES ($1, 'ON_SALE', 'Đêm nhạc A', 1), ($2, 'ON_SALE', 'Hội thảo B', 1)`,
		s.eventA, s.eventB)
	e.exec(t, `INSERT INTO sale_show (id, event_id, status, starts_at, name) VALUES
        ($1, $2, 'SCHEDULED', now() + interval '30 days', 'Suất tối'), ($3, $4, 'SCHEDULED', now() + interval '40 days', NULL)`,
		s.showA, s.eventA, s.showB, s.eventB)
	tt := func(show string, seq int, code, name string, price int64) string {
		var id string
		require.NoError(t, e.pool.QueryRow(bg, `INSERT INTO ticket_type (show_id, seq_no, code, name, price, mode, capacity,
            max_per_order, sale_starts_at, sale_ends_at)
          VALUES ($1, $2, $3, $4, $5, 'GA', 100, 10, now() - interval '1 hour', now() + interval '1 day') RETURNING id::text`,
			show, seq, code, name, price).Scan(&id))
		return id
	}
	s.vip, s.std, s.ga = tt(s.showA, 1, "VIP", "VIP", 1000000), tt(s.showA, 2, "STD", "Thường", 500000), tt(s.showB, 1, "GA", "Vé vào cửa", 300000)
	h1, h2, h3 := time.Hour, 2*time.Hour, 3*time.Hour
	an := [3]string{"=Nguyễn An", "An@Example.com", "+84912345678"}
	binh := [3]string{"Trần Bình", "binh@example.com", "+84987654321"}
	// 1: event A, PAID by VNPay, VIP (seat A-1) + Thường, 10 000 đ payment fee
	s.o1 = e.seedOrder(t, s, "DTSALE000001", s.eventA, s.showA, "PAID", &h1, 10000, 0, an, "VNPAY", "VNPAY", "REFA1", "VNP123",
		seedItem{tt: s.vip, seat: "A-1", price: 1000000}, seedItem{tt: s.std, price: 500000})
	// 2: event A, MoMo, 2 × Thường, one refunded (a partial refund)
	s.o2 = e.seedOrder(t, s, "DTSALE000002", s.eventA, s.showA, "PARTIALLY_REFUNDED", &h2, 0, 500000, binh, "MOMO", "MOMO_WALLET", "REFA2", "MOMO456",
		seedItem{tt: s.std, price: 500000}, seedItem{tt: s.std, price: 500000, refunded: 500000, status: "REFUNDED"})
	// 3: event B, FULFILLED by VNPay
	s.o3 = e.seedOrder(t, s, "DTSALE000003", s.eventB, s.showB, "FULFILLED", &h3, 0, 0, binh, "VNPAY", "VNPAY", "REFB3", "VNP789",
		seedItem{tt: s.ga, price: 300000})
	// 4: event A, never paid (EXPIRED, a failed attempt); 5: event B, still PENDING_PAYMENT
	s.o4 = e.seedOrder(t, s, "DTSALE000004", s.eventA, s.showA, "EXPIRED", nil, 0, 0, an, "", "VNPAY", "REFX4", "",
		seedItem{tt: s.std, price: 500000})
	s.o5 = e.seedOrder(t, s, "DTSALE000005", s.eventB, s.showB, "PENDING_PAYMENT", nil, 0, 0, binh, "", "", "", "",
		seedItem{tt: s.ga, price: 300000})
	return s
}

func saleItems(t *testing.T, r resp) []map[string]any {
	t.Helper()
	require.Equal(t, 200, r.code, r.raw)
	out := []map[string]any{}
	for _, it := range r.body["items"].([]any) {
		out = append(out, it.(map[string]any))
	}
	return out
}

func orderIDs(items []map[string]any) []string {
	out := []string{}
	for _, it := range items {
		out = append(out, it["orderId"].(string))
	}
	return out
}

func TestAdminSales(t *testing.T) {
	e := startEnv(t)
	r := chi.NewRouter()
	m := New(e.pool, adapters.MockStaffAuth{}, slog.New(slog.DiscardHandler))
	m.Mount(r)
	e.h = r
	s := seedSales(t, e)
	list := func(query string) []map[string]any {
		t.Helper()
		return saleItems(t, e.api("GET", "/v1/admin/sales?"+query, nil))
	}

	// staff only
	for _, p := range []string{"/v1/admin/sales", "/v1/admin/sales/summary", "/v1/admin/sales/export.csv"} {
		res := e.call("GET", p, nil, "", "")
		require.Equal(t, 401, res.code, p)
		require.Equal(t, "UNAUTHENTICATED", res.errCode(), p)
	}
	// validation, on the three routes
	for _, bad := range []string{"eventId=x", "status=NOPE", "status=EXPIRED", "provider=PAYPAL", "from=2026-12-01", "q=ab"} {
		for _, p := range []string{"/v1/admin/sales", "/v1/admin/sales/summary", "/v1/admin/sales/export.csv"} {
			res := e.api("GET", p+"?"+bad, nil)
			require.Equal(t, 400, res.code, p+"?"+bad)
			require.Equal(t, "VALIDATION_FAILED", res.errCode())
		}
	}
	for _, bad := range []string{"limit=0", "limit=201", "limit=x", "cursor=nope"} {
		require.Equal(t, 400, e.api("GET", "/v1/admin/sales?"+bad, nil).code, bad)
	}

	// default: the tickets of the orders that were paid, newest payment first; the unpaid orders are not there
	all := list("")
	require.Equal(t, []string{s.o1, s.o1, s.o2, s.o2, s.o3}, orderIDs(all))
	var vip map[string]any
	for _, it := range all[:2] {
		if it["ticketTypeId"] == s.vip {
			vip = it
		}
	}
	require.NotNil(t, vip)
	for k, want := range map[string]any{"orderCode": "DTSALE000001", "orderStatus": "PAID", "eventId": s.eventA, "eventTitle": "Đêm nhạc A",
		"showId": s.showA, "showName": "Suất tối", "ticketTypeName": "VIP", "seatLabel": "A-1", "itemStatus": "ACTIVE",
		"buyerName": "=Nguyễn An", "buyerEmail": "An@Example.com", "buyerPhone": "+84912345678",
		"provider": "VNPAY", "method": "VNPAY", "providerRef": "REFA1", "providerTxnId": "VNP123"} {
		require.Equal(t, want, vip[k], k)
	}
	for k, want := range map[string]int64{"unitPrice": 1000000, "discountAmount": 0, "serviceFeeAmount": 0, "refundedAmount": 0,
		"attemptAmount": 1510000, "paymentFeeAmount": 10000, "orderTotalAmount": 1510000, "orderRefundedAmount": 0} {
		require.EqualValues(t, want, vip[k], k)
	}
	paidAt, err := time.Parse(time.RFC3339Nano, vip["paidAt"].(string))
	require.NoError(t, err)
	require.True(t, paidAt.Equal(s.t0.Add(-time.Hour)))
	require.NotEmpty(t, vip["customerId"])
	require.NotEmpty(t, vip["createdAt"])
	require.NotEmpty(t, vip["showStartsAt"])
	require.Nil(t, all[4]["showName"])
	require.Nil(t, all[4]["seatLabel"])

	// keyset pages: 2 + 2 + 1, no row twice, none missing (a page boundary inside an order)
	seen := []string{}
	cursor := ""
	for page := 0; ; page++ {
		require.Less(t, page, 5)
		res := e.api("GET", "/v1/admin/sales?limit=2&cursor="+cursor, nil)
		items := saleItems(t, res)
		for _, it := range items {
			seen = append(seen, it["itemId"].(string))
		}
		next, _ := res.body["nextCursor"].(string)
		if next == "" {
			require.Nil(t, res.body["nextCursor"])
			require.Len(t, items, 1)
			break
		}
		require.Len(t, items, 2)
		cursor = next
	}
	want := []string{}
	for _, it := range all {
		want = append(want, it["itemId"].(string))
	}
	require.Equal(t, want, seen)

	// filters
	require.Equal(t, []string{s.o1, s.o1, s.o2, s.o2}, orderIDs(list("eventId="+s.eventA)))
	require.Equal(t, []string{s.o3}, orderIDs(list("showId="+s.showB)))
	require.Equal(t, []string{s.o2, s.o2}, orderIDs(list("provider=MOMO")))
	require.Equal(t, []string{s.o1, s.o1, s.o3}, orderIDs(list("method=VNPAY")))
	require.Equal(t, []string{s.o2, s.o2}, orderIDs(list("status=PARTIALLY_REFUNDED")))
	require.Empty(t, list("status=REFUNDED"))
	ts := func(d time.Duration) string { return url.QueryEscape(s.t0.Add(-d).Format(time.RFC3339)) }
	require.Equal(t, []string{s.o2, s.o2}, orderIDs(list("from="+ts(150*time.Minute)+"&to="+ts(90*time.Minute))))
	require.Equal(t, []string{s.o2, s.o2}, orderIDs(list("from="+ts(2*time.Hour)+"&to="+ts(time.Hour)))) // from ≤ paid_at < to
	// q: order code, e-mail (any case), phone (0… = +84…), gateway transaction id, our gateway reference
	require.Equal(t, []string{s.o3}, orderIDs(list("q=dtsale000003")))
	require.Equal(t, []string{s.o1, s.o1}, orderIDs(list("q=an@example.com")))
	require.Equal(t, []string{s.o1, s.o1}, orderIDs(list("q=0912345678")))
	require.Equal(t, []string{s.o2, s.o2, s.o3}, orderIDs(list("q=%2B84987654321")))
	require.Equal(t, []string{s.o1, s.o1}, orderIDs(list("q=VNP123")))
	require.Equal(t, []string{s.o2, s.o2}, orderIDs(list("q=REFA2")))
	require.Empty(t, list("q=DTSALE00000"))                      // exact, not a prefix
	require.Empty(t, list("q=REFX4"))                            // the failed attempt of an order never paid
	require.Empty(t, list("q=an@example.com&eventId="+s.eventB)) // q and the other filters together
	// an unpaid status, with its event: listed, without a payment
	exp := list("status=EXPIRED&eventId=" + s.eventA)
	require.Equal(t, []string{s.o4}, orderIDs(exp))
	require.Nil(t, exp[0]["paidAt"])
	require.Nil(t, exp[0]["provider"])
	require.Nil(t, exp[0]["attemptAmount"])
	require.Equal(t, []string{s.o4}, orderIDs(list("status=EXPIRED&eventId="+s.eventA+"&q=REFX4")))
	require.Equal(t, []string{s.o5}, orderIDs(list("status=PENDING_PAYMENT&showId="+s.showB)))

	// summary: from orders and their paid attempts (order 1's total is counted once, not once per ticket)
	sum := e.api("GET", "/v1/admin/sales/summary", nil)
	require.Equal(t, 200, sum.code, sum.raw)
	totals := sum.body["totals"].(map[string]any)
	for k, want := range map[string]int64{"orders": 3, "paidOrders": 3, "ticketsSold": 5, "ticketsRefunded": 1, "grossAmount": 2810000,
		"gatewayAmount": 2810000, "paymentFeeAmount": 10000, "refundedAmount": 500000, "netAmount": 2310000} {
		require.EqualValues(t, want, totals[k], k)
	}
	byPay := map[string]map[string]any{}
	for _, g := range sum.body["byPayment"].([]any) {
		m := g.(map[string]any)
		byPay[fmt.Sprint(m["provider"], "/", m["method"])] = m
	}
	require.Len(t, byPay, 2)
	for k, want := range map[string]int64{"paidOrders": 2, "ticketsSold": 3, "grossAmount": 1810000, "paymentFeeAmount": 10000,
		"refundedAmount": 0, "netAmount": 1810000} {
		require.EqualValues(t, want, byPay["VNPAY/VNPAY"][k], k)
	}
	for k, want := range map[string]int64{"paidOrders": 1, "ticketsSold": 2, "ticketsRefunded": 1, "grossAmount": 1000000,
		"refundedAmount": 500000, "netAmount": 500000} {
		require.EqualValues(t, want, byPay["MOMO/MOMO_WALLET"][k], k)
	}
	byType := map[string]map[string]any{}
	for _, g := range sum.body["byTicketType"].([]any) {
		m := g.(map[string]any)
		byType[m["ticketTypeId"].(string)] = m
	}
	require.Len(t, byType, 3)
	require.Equal(t, false, sum.body["byTicketTypeTruncated"])
	for k, want := range map[string]int64{"tickets": 3, "ticketsRefunded": 1, "unitPriceAmount": 1500000, "refundedAmount": 500000,
		"netAmount": 1000000} {
		require.EqualValues(t, want, byType[s.std][k], k)
	}
	require.EqualValues(t, 1, byType[s.vip]["tickets"])
	require.Equal(t, "Đêm nhạc A", byType[s.vip]["eventTitle"])
	require.Equal(t, "Vé vào cửa", byType[s.ga]["ticketTypeName"])
	// the same filters as the list
	sum = e.api("GET", "/v1/admin/sales/summary?eventId="+s.eventA+"&provider=VNPAY", nil)
	totals = sum.body["totals"].(map[string]any)
	require.EqualValues(t, 1, totals["paidOrders"])
	require.EqualValues(t, 1510000, totals["grossAmount"])
	require.Len(t, sum.body["byTicketType"].([]any), 2)
	// an unpaid status: orders are counted, nothing was collected
	sum = e.api("GET", "/v1/admin/sales/summary?status=EXPIRED&eventId="+s.eventA, nil)
	totals = sum.body["totals"].(map[string]any)
	require.EqualValues(t, 1, totals["orders"])
	require.EqualValues(t, 0, totals["paidOrders"])
	require.EqualValues(t, 0, totals["ticketsSold"])
	require.EqualValues(t, 0, totals["grossAmount"])
	require.Empty(t, sum.body["byTicketType"].([]any))

	// CSV: BOM, header, one line per ticket, formula cells guarded; audited
	req := httptest.NewRequest("GET", "/v1/admin/sales/export.csv?eventId="+s.eventA, nil)
	req.Header.Set("X-Dev-Staff", staff)
	rec := httptest.NewRecorder()
	e.h.ServeHTTP(rec, req)
	require.Equal(t, 200, rec.Code, rec.Body.String())
	require.Equal(t, "text/csv; charset=utf-8", rec.Header().Get("Content-Type"))
	require.Equal(t, "no-store", rec.Header().Get("Cache-Control"))
	require.Regexp(t, `^attachment; filename="sales-\d{8}-\d{6}\.csv"$`, rec.Header().Get("Content-Disposition"))
	body := rec.Body.String()
	require.True(t, strings.HasPrefix(body, "\xEF\xBB\xBF"), "UTF-8 BOM")
	recs, err := csv.NewReader(strings.NewReader(strings.TrimPrefix(body, "\xEF\xBB\xBF"))).ReadAll()
	require.NoError(t, err)
	require.Equal(t, salesCSVHeader, recs[0])
	require.Len(t, recs, 1+4)
	col := func(row []string, name string) string {
		for i, h := range salesCSVHeader {
			if h == name {
				return row[i]
			}
		}
		t.Fatalf("no column %s", name)
		return ""
	}
	first := recs[1]
	require.Equal(t, "DTSALE000001", col(first, "order_code"))
	require.Equal(t, "'=Nguyễn An", col(first, "buyer_name"))
	require.Equal(t, "'+84912345678", col(first, "buyer_phone"))
	require.Equal(t, "An@Example.com", col(first, "buyer_email"))
	require.Equal(t, "Đêm nhạc A", col(first, "event"))
	require.Equal(t, "VNP123", col(first, "provider_txn_id"))
	require.Equal(t, "1510000", col(first, "order_total"))
	require.Equal(t, s.t0.Add(-time.Hour).In(salesCSVTime).Format(time.RFC3339), col(first, "paid_at"))
	refunded := recs[3] // order 2's two tickets come in item id order
	if col(refunded, "item_status") != "REFUNDED" {
		refunded = recs[4]
	}
	require.Equal(t, "REFUNDED", col(refunded, "item_status"))
	require.Equal(t, "500000", col(refunded, "item_refunded"))
	require.Equal(t, "DTSALE000002", col(refunded, "order_code"))
	require.EqualValues(t, 1, e.scalar(t, `SELECT count(*) FROM audit_log WHERE action = 'SALES_EXPORT' AND actor = $1 AND target = $2
      AND details->>'rows' = '4' AND details->'filter'->>'eventId' = $2`, staff, s.eventA))

	// more rows than the cap: refused before a byte, never a silently cut file, and nothing audited
	m.salesExportMax = 4
	big := e.api("GET", "/v1/admin/sales/export.csv", nil)
	require.Equal(t, 422, big.code, big.raw)
	require.Equal(t, "EXPORT_TOO_LARGE", big.errCode())
	require.EqualValues(t, 4, big.body["error"].(map[string]any)["details"].(map[string]any)["maxRows"])
	ok := e.api("GET", "/v1/admin/sales/export.csv?provider=VNPAY", nil) // 3 rows ≤ 4
	require.Equal(t, 200, ok.code)
	require.EqualValues(t, 2, e.scalar(t, `SELECT count(*) FROM audit_log WHERE action = 'SALES_EXPORT'`))
	require.EqualValues(t, 1, e.scalar(t, `SELECT count(*) FROM audit_log WHERE action = 'SALES_EXPORT' AND target = 'sales'`))

	// the report's q lookups use the buyer indexes of commerce/00012
	require.EqualValues(t, 2, e.scalar(t, `SELECT count(*) FROM pg_indexes WHERE schemaname = 'commerce'
      AND indexname IN ('orders_buyer_email', 'orders_buyer_phone')`))
}
