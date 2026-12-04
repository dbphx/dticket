//go:build int

package commercehttp

import (
	"encoding/csv"
	"errors"
	"fmt"
	"log/slog"
	"net/http/httptest"
	"net/url"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/go-chi/chi/v5"
	"github.com/google/uuid"
	"github.com/stretchr/testify/require"

	"github.com/dticket/backend/internal/wr/adapters"
)

// reconSeed: one event, one show, one ticket type; orders and attempts are added by the helpers.
type reconSeed struct {
	e                *env
	t                *testing.T
	event, show, typ string
	n                int
}

func day(month time.Month, d, hour int) time.Time {
	return time.Date(2026, month, d, hour, 0, 0, 0, time.UTC)
}

// order inserts an order with n items of price each; paidAt nil = never paid.
func (s *reconSeed) order(status string, paidAt *time.Time, n int, price, refunded int64, itemStatus string) string {
	s.t.Helper()
	s.n++
	id := uuid.NewString()
	s.e.exec(s.t, `INSERT INTO orders (id, code, customer_id, event_id, show_id, status, subtotal_amount, total_amount,
        refunded_amount, pricing_snapshot, buyer_name, buyer_email, buyer_phone, paid_at, created_at)
      VALUES ($1, $2, $3, $4, $5, $6::order_status, $7::bigint, $7::bigint, $8, '{}', 'Khách', 'k@example.com', '+84900000001', $9, $10)`,
		id, fmt.Sprintf("DTRECON%05d", s.n), uuid.NewString(), s.event, s.show, status, int64(n)*price, refunded, paidAt,
		day(time.October, 1, 0).Add(time.Duration(s.n)*time.Minute))
	for i := 0; i < n; i++ {
		var r int64
		if itemStatus == "REFUNDED" {
			r = price
		}
		s.e.exec(s.t, `INSERT INTO order_item (order_id, ticket_type_id, unit_price, refunded_amount, status) VALUES ($1, $2, $3, $4, $5)`,
			id, s.typ, price, r, itemStatus)
	}
	return id
}

// attempt inserts an attempt; paid = it becomes the order's paid attempt. at is succeeded_at (SUCCEEDED) and
// updated_at.
func (s *reconSeed) attempt(order string, seq int, provider, status, txn string, amount int64, at time.Time, paid bool) string {
	s.t.Helper()
	id := uuid.NewString()
	var succeeded any
	if status == "SUCCEEDED" {
		succeeded = at
	}
	s.e.exec(s.t, `INSERT INTO payment_attempt (id, order_id, seq, provider, method, provider_ref, provider_txn_id, amount,
        pricing_snapshot, status, succeeded_at, updated_at)
      VALUES ($1, $2, $3, $4::payment_provider, $4, $5, $6, $7, '{}', $8::attempt_status, $9, $10)`,
		id, order, seq, provider, "REF-"+txn, txn, amount, status, succeeded, at)
	if paid {
		s.e.exec(s.t, `UPDATE orders SET paid_attempt_id = $2 WHERE id = $1`, order, id)
	}
	return id
}

// refund inserts a refund row; completedAt nil = not completed.
func (s *reconSeed) refund(order, attempt, kind, status string, amount int64, createdAt time.Time, completedAt *time.Time) {
	s.t.Helper()
	s.e.exec(s.t, `INSERT INTO refund (order_id, payment_attempt_id, kind, status, amount, created_at, completed_at)
      VALUES ($1, $2, $3::refund_kind, $4::refund_status, $5, $6, $7)`, order, attempt, kind, status, amount, createdAt, completedAt)
}

func num(t *testing.T, m map[string]any, path ...string) int64 {
	t.Helper()
	var v any = m
	for _, k := range path {
		mm, ok := v.(map[string]any)
		require.True(t, ok, strings.Join(path, "."))
		v = mm[k]
	}
	f, ok := v.(float64)
	require.True(t, ok, strings.Join(path, "."))
	return int64(f)
}

// The cases a gateway statement shows and a plain "paid orders" list does not: a full refund in another
// month, a duplicate and a late payment (money taken outside the paid attempt), an amount mismatch, a failed
// then a succeeded attempt, a paid order without a paid attempt, equal paid_at across pages.
func TestAdminSalesReconciliation(t *testing.T) {
	e := startEnv(t)
	r := chi.NewRouter()
	m := New(e.pool, adapters.MockStaffAuth{}, slog.New(slog.DiscardHandler))
	m.Mount(r)
	e.h = r
	s := &reconSeed{e: e, t: t, event: uuid.NewString(), show: uuid.NewString()}
	e.exec(t, `INSERT INTO sale_event (id, status, title, version) VALUES ($1, 'ON_SALE', 'Đối soát', 1)`, s.event)
	e.exec(t, `INSERT INTO sale_show (id, event_id, status, starts_at) VALUES ($1, $2, 'SCHEDULED', now() + interval '30 days')`, s.show, s.event)
	require.NoError(t, e.pool.QueryRow(bg, `INSERT INTO ticket_type (show_id, seq_no, code, name, price, mode, capacity, max_per_order,
        sale_starts_at, sale_ends_at) VALUES ($1, 1, 'GA', 'Vé', 100000, 'GA', 100, 10, now() - interval '1 hour', now() + interval '1 day')
      RETURNING id::text`, s.show).Scan(&s.typ))
	at := func(tm time.Time) *time.Time { return &tm }

	// A: paid in November (2 tickets, 200 000), fully refunded; the refund completed on 5 December
	a := s.order("REFUNDED", at(day(time.November, 10, 5)), 2, 100000, 200000, "REFUNDED")
	aAtt := s.attempt(a, 1, "VNPAY", "SUCCEEDED", "TXN-A", 200000, day(time.November, 10, 5), true)
	s.refund(a, aAtt, "CUSTOMER", "SUCCEEDED", 200000, day(time.December, 4, 5), at(day(time.December, 5, 5)))
	// B: paid by VNPay on 1 December (2 × 50 000); the buyer also paid by MoMo: a duplicate, refunded on the 2nd
	b := s.order("PAID", at(day(time.December, 1, 3)), 2, 50000, 0, "ACTIVE")
	s.attempt(b, 1, "VNPAY", "SUCCEEDED", "TXN-B", 100000, day(time.December, 1, 3), true)
	bDup := s.attempt(b, 2, "MOMO", "SUCCEEDED", "DUP-TXN", 100000, day(time.December, 1, 4), false)
	s.refund(b, bDup, "DUPLICATE_PAYMENT", "SUCCEEDED", 100000, day(time.December, 1, 4), at(day(time.December, 2, 4)))
	// C: a failed VNPay attempt, then paid by MoMo
	c := s.order("PAID", at(day(time.December, 3, 3)), 1, 100000, 0, "ACTIVE")
	s.attempt(c, 1, "VNPAY", "FAILED", "TXN-C-FAILED", 100000, day(time.December, 3, 2), false)
	s.attempt(c, 2, "MOMO", "SUCCEEDED", "TXN-C", 100000, day(time.December, 3, 3), true)
	// D: paid_at without a paid attempt (data that should not exist: it must show, not vanish)
	d := s.order("PAID", at(day(time.December, 4, 3)), 1, 100000, 0, "ACTIVE")
	// E1..E3: the same paid_at to the microsecond
	same := day(time.December, 6, 3)
	var es []string
	for i := 0; i < 3; i++ {
		o := s.order("PAID", &same, 1, 100000, 0, "ACTIVE")
		s.attempt(o, 1, "VNPAY", "SUCCEEDED", fmt.Sprintf("TXN-E%d", i), 100000, same, true)
		es = append(es, o)
	}
	// F: expired, then paid late: never PAID, the money is being refunded (APPROVED, not completed)
	f := s.order("EXPIRED", nil, 1, 100000, 0, "ACTIVE")
	fAtt := s.attempt(f, 1, "VNPAY", "SUCCEEDED", "LATE-TXN", 100000, day(time.December, 7, 3), false)
	s.refund(f, fAtt, "LATE_PAYMENT", "APPROVED", 100000, day(time.December, 7, 3), nil)
	// G: the gateway reported 90 000 for a 100 000 attempt: AMOUNT_MISMATCH, a refund of what came in is REQUESTED
	g := s.order("EXPIRED", nil, 1, 100000, 0, "ACTIVE")
	gAtt := s.attempt(g, 1, "VNPAY", "AMOUNT_MISMATCH", "MISMATCH-TXN", 100000, day(time.December, 8, 3), false)
	s.refund(g, gAtt, "AMOUNT_MISMATCH", "REQUESTED", 90000, day(time.December, 8, 3), nil)

	// H: another mismatch, recorded (and its refund requested) on 30 November; the attempt row was touched again on
	// 2 December (a later gateway query): it is November's
	hh := s.order("EXPIRED", nil, 1, 100000, 0, "ACTIVE")
	hAtt := s.attempt(hh, 1, "VNPAY", "AMOUNT_MISMATCH", "MISMATCH-NOV", 100000, day(time.December, 2, 3), false)
	s.refund(hh, hAtt, "AMOUNT_MISMATCH", "REQUESTED", 80000, day(time.November, 30, 3), nil)

	december := "from=" + url.QueryEscape("2026-12-01T00:00:00+07:00") + "&to=" + url.QueryEscape("2027-01-01T00:00:00+07:00")
	november := "from=" + url.QueryEscape("2026-11-01T00:00:00+07:00") + "&to=" + url.QueryEscape("2026-12-01T00:00:00+07:00")
	summary := func(query string) map[string]any {
		t.Helper()
		res := e.api("GET", "/v1/admin/sales/summary?"+query, nil)
		require.Equal(t, 200, res.code, res.raw)
		return res.body
	}
	list := func(query string) []map[string]any {
		t.Helper()
		return saleItems(t, e.api("GET", "/v1/admin/sales?"+query, nil))
	}

	// ----- December -----
	dec := summary(december)
	for k, want := range map[string]int64{"orders": 6, "paidOrders": 6, "ticketsSold": 7, "ticketsRefunded": 0, "grossAmount": 600000,
		"gatewayAmount":    500000, // D has no attempt
		"paymentFeeAmount": 0, "providerFeeEstimateAmount": 0,
		"refundedAmount": 0, // A was paid in November: its refund is not of these orders
		"netAmount":      600000} {
		require.Equal(t, want, num(t, dec, "totals", k), k)
	}
	byPay := map[string]map[string]any{}
	for _, x := range dec["byPayment"].([]any) {
		mm := x.(map[string]any)
		byPay[fmt.Sprint(mm["provider"])] = mm
	}
	require.Len(t, byPay, 3)
	require.Equal(t, int64(4), num(t, byPay["VNPAY"], "paidOrders")) // B + E1..E3
	require.Equal(t, int64(400000), num(t, byPay["VNPAY"], "grossAmount"))
	require.Equal(t, int64(5), num(t, byPay["VNPAY"], "ticketsSold"))
	// C: the failed VNPay attempt counts nowhere; the order is MoMo's, once. B's duplicate is not MoMo revenue
	require.Equal(t, int64(1), num(t, byPay["MOMO"], "paidOrders"))
	require.Equal(t, int64(100000), num(t, byPay["MOMO"], "grossAmount"))
	require.Equal(t, int64(100000), num(t, byPay["MOMO"], "gatewayAmount"))
	require.Equal(t, int64(1), num(t, byPay["<nil>"], "paidOrders")) // D
	require.Equal(t, int64(100000), num(t, byPay["<nil>"], "grossAmount"))
	require.Equal(t, int64(0), num(t, byPay["<nil>"], "gatewayAmount"))
	require.Equal(t, int64(1), num(t, byPay["<nil>"], "ticketsSold"))

	// the gateway's money outside the paid attempts: B's duplicate (MoMo, refunded), F's late payment and G's
	// mismatch (VNPay, refunds not completed)
	for k, want := range map[string]int64{"attempts": 2, "amount": 200000, "mismatchAttempts": 1, "mismatchReceivedAmount": 90000,
		"refundsCompleted": 1, "refundsCompletedAmount": 100000, "refundsOpen": 2, "refundsOpenAmount": 190000,
		"refundsRejected": 0, "refundsRejectedAmount": 0} {
		require.Equal(t, want, num(t, dec, "otherPayments", "totals", k), k)
	}
	other := map[string]map[string]any{}
	for _, x := range dec["otherPayments"].(map[string]any)["byProvider"].([]any) {
		mm := x.(map[string]any)
		other[mm["provider"].(string)] = mm
	}
	require.Len(t, other, 2)
	require.Equal(t, int64(1), num(t, other["MOMO"], "attempts"))
	require.Equal(t, int64(100000), num(t, other["MOMO"], "refundsCompletedAmount"))
	require.Equal(t, int64(1), num(t, other["VNPAY"], "attempts"))
	require.Equal(t, int64(1), num(t, other["VNPAY"], "mismatchAttempts"))
	require.Equal(t, int64(190000), num(t, other["VNPAY"], "refundsOpenAmount"))
	require.Equal(t, int64(500000+200000+90000), num(t, dec, "gatewayCollectedAmount"))

	// refunds by their own date: A's (paid in November, refunded on 5 December) and B's duplicate; F's and G's wait
	require.Equal(t, int64(2), num(t, dec, "refundsInPeriod", "completed", "count"))
	require.Equal(t, int64(300000), num(t, dec, "refundsInPeriod", "completed", "amount"))
	require.Equal(t, int64(2), num(t, dec, "refundsInPeriod", "open", "count"))
	require.Equal(t, int64(190000), num(t, dec, "refundsInPeriod", "open", "amount"))

	// ----- November: A's sale, with its refund on the order but no refund dated in the month -----
	nov := summary(november)
	for k, want := range map[string]int64{"paidOrders": 1, "ticketsSold": 2, "ticketsRefunded": 2, "grossAmount": 200000,
		"gatewayAmount": 200000, "refundedAmount": 200000, "netAmount": 0} {
		require.Equal(t, want, num(t, nov, "totals", k), k)
	}
	require.Equal(t, int64(0), num(t, nov, "refundsInPeriod", "completed", "count"))
	require.Equal(t, int64(0), num(t, nov, "otherPayments", "totals", "attempts"))
	require.Equal(t, int64(1), num(t, nov, "otherPayments", "totals", "mismatchAttempts")) // H, by its refund's date
	require.Equal(t, int64(80000), num(t, nov, "otherPayments", "totals", "mismatchReceivedAmount"))
	require.Equal(t, int64(1), num(t, nov, "refundsInPeriod", "open", "count"))
	require.Equal(t, int64(200000+80000), num(t, nov, "gatewayCollectedAmount"))

	// ----- no dates: everything once -----
	all := summary("eventId=" + s.event)
	require.Equal(t, int64(7), num(t, all, "totals", "paidOrders"))
	require.Equal(t, int64(800000), num(t, all, "totals", "grossAmount"))
	require.Equal(t, int64(200000), num(t, all, "totals", "refundedAmount"))
	require.Equal(t, int64(600000), num(t, all, "totals", "netAmount"))
	require.Equal(t, int64(300000), num(t, all, "refundsInPeriod", "completed", "amount"))
	require.Equal(t, int64(700000+200000+90000+80000), num(t, all, "gatewayCollectedAmount"))

	// ----- the provider filter reaches the two new blocks through the attempt -----
	momo := summary(december + "&provider=MOMO")
	require.Equal(t, int64(1), num(t, momo, "totals", "paidOrders"))
	require.Equal(t, int64(1), num(t, momo, "otherPayments", "totals", "attempts"))
	require.Equal(t, int64(0), num(t, momo, "otherPayments", "totals", "mismatchAttempts"))
	require.Equal(t, int64(100000), num(t, momo, "refundsInPeriod", "completed", "amount")) // B's duplicate only
	require.Equal(t, int64(0), num(t, momo, "refundsInPeriod", "open", "count"))
	require.Equal(t, int64(200000), num(t, momo, "gatewayCollectedAmount"))

	// ----- q that names another attempt than the paid one -----
	dup := list("q=DUP-TXN")
	require.Len(t, dup, 2) // B's two tickets
	for _, row := range dup {
		require.Equal(t, b, row["orderId"])
		require.Equal(t, "VNPAY", row["provider"]) // the order's own payment
		require.Equal(t, "TXN-B", row["providerTxnId"])
		ma := row["matchedAttempt"].(map[string]any)
		require.Equal(t, "MOMO", ma["provider"])
		require.Equal(t, "DUP-TXN", ma["providerTxnId"])
		require.Equal(t, "REF-DUP-TXN", ma["providerRef"])
		require.Equal(t, "SUCCEEDED", ma["status"])
		require.EqualValues(t, 100000, ma["amount"])
		require.Equal(t, false, ma["isPaidAttempt"])
	}
	require.Equal(t, "MOMO", list("q=REF-DUP-TXN")[0]["matchedAttempt"].(map[string]any)["provider"]) // by our reference too
	paid := list("q=TXN-B")
	require.Len(t, paid, 2)
	require.Nil(t, paid[0]["matchedAttempt"]) // the paid attempt itself: nothing to warn about
	failed := list("q=TXN-C-FAILED")
	require.Equal(t, []string{c}, orderIDs(failed))
	require.Equal(t, "MOMO", failed[0]["provider"])
	require.Equal(t, "FAILED", failed[0]["matchedAttempt"].(map[string]any)["status"])
	// a late payment of an order that was never paid: found without an event, shown as what it is
	late := list("q=LATE-TXN")
	require.Equal(t, []string{f}, orderIDs(late))
	require.Equal(t, "EXPIRED", late[0]["orderStatus"])
	require.Nil(t, late[0]["paidAt"])
	require.Nil(t, late[0]["provider"])
	require.Equal(t, "SUCCEEDED", late[0]["matchedAttempt"].(map[string]any)["status"])
	require.EqualValues(t, 100000, late[0]["matchedAttempt"].(map[string]any)["amount"])
	mis := list("q=MISMATCH-TXN")
	require.Equal(t, []string{g}, orderIDs(mis))
	require.Equal(t, "AMOUNT_MISMATCH", mis[0]["matchedAttempt"].(map[string]any)["status"])
	require.Empty(t, list("q=LATE-TXN&status=PAID")) // a paid status means paid orders
	lateSum := summary("q=LATE-TXN")                 // counted as an order of the filter, with no sale
	require.Equal(t, int64(1), num(t, lateSum, "totals", "orders"))
	require.Equal(t, int64(0), num(t, lateSum, "totals", "paidOrders"))
	require.Equal(t, int64(0), num(t, lateSum, "totals", "grossAmount"))
	require.Equal(t, int64(100000), num(t, lateSum, "otherPayments", "totals", "amount"))
	// a buyer's e-mail finds paid orders and the two that took money another way, newest first, pages hold
	byMail := []string{}
	cursor := ""
	for page := 0; ; page++ {
		require.Less(t, page, 10)
		res := e.api("GET", "/v1/admin/sales?limit=4&q=k@example.com&cursor="+cursor, nil)
		for _, it := range saleItems(t, res) {
			byMail = append(byMail, it["itemId"].(string))
		}
		if cursor, _ = res.body["nextCursor"].(string); cursor == "" {
			break
		}
	}
	require.Len(t, byMail, 9) // A2 + B2 + C1 + D1 + E3 (F and G: the e-mail names no attempt of theirs)
	require.Len(t, uniq(byMail), 9)

	// ----- the same paid_at on three orders: no row lost or repeated at any page size -----
	sameDay := "from=" + url.QueryEscape("2026-12-06T00:00:00Z") + "&to=" + url.QueryEscape("2026-12-07T00:00:00Z")
	for _, limit := range []int{1, 2} {
		got := []string{}
		cursor := ""
		for page := 0; ; page++ {
			require.Less(t, page, 5)
			res := e.api("GET", fmt.Sprintf("/v1/admin/sales?%s&limit=%d&cursor=%s", sameDay, limit, cursor), nil)
			got = append(got, orderIDs(saleItems(t, res))...)
			if cursor, _ = res.body["nextCursor"].(string); cursor == "" {
				break
			}
		}
		require.ElementsMatch(t, es, got, "limit %d", limit)
	}

	// ----- list, summary and CSV agree under one filter -----
	rows := []map[string]any{}
	cursor = ""
	for page := 0; ; page++ {
		require.Less(t, page, 10)
		res := e.api("GET", "/v1/admin/sales?limit=3&"+december+"&cursor="+cursor, nil)
		rows = append(rows, saleItems(t, res)...)
		if cursor, _ = res.body["nextCursor"].(string); cursor == "" {
			break
		}
	}
	listTotal, listAttempt := map[string]int64{}, map[string]int64{}
	var listUnit int64
	for _, row := range rows {
		id := row["orderId"].(string)
		listTotal[id] = int64(row["orderTotalAmount"].(float64))
		if v, ok := row["attemptAmount"].(float64); ok {
			listAttempt[id] = int64(v)
		}
		listUnit += int64(row["unitPrice"].(float64))
	}
	require.Len(t, rows, int(num(t, dec, "totals", "ticketsSold")))
	require.Len(t, listTotal, int(num(t, dec, "totals", "paidOrders")))
	require.Equal(t, num(t, dec, "totals", "grossAmount"), sum(listTotal))
	require.Equal(t, num(t, dec, "totals", "gatewayAmount"), sum(listAttempt))
	require.Equal(t, int64(600000), listUnit)
	require.NotContains(t, listTotal, d+"x")
	require.Contains(t, listTotal, d)

	req := httptest.NewRequest("GET", "/v1/admin/sales/export.csv?"+december, nil)
	req.Header.Set("X-Dev-Staff", staff)
	rec := httptest.NewRecorder()
	e.h.ServeHTTP(rec, req)
	require.Equal(t, 200, rec.Code, rec.Body.String())
	require.Equal(t, strconv.Itoa(rec.Body.Len()), rec.Header().Get("Content-Length")) // the whole file or nothing
	recs, err := csv.NewReader(strings.NewReader(strings.TrimPrefix(rec.Body.String(), "\xEF\xBB\xBF"))).ReadAll()
	require.NoError(t, err)
	col := func(name string) int {
		for i, h := range recs[0] {
			if h == name {
				return i
			}
		}
		t.Fatalf("no column %s", name)
		return -1
	}
	csvTotal, csvAttempt := map[string]int64{}, map[string]int64{}
	for _, rr := range recs[1:] {
		v, err := strconv.ParseInt(rr[col("order_total")], 10, 64)
		require.NoError(t, err)
		csvTotal[rr[col("order_id")]] = v
		if a := rr[col("attempt_amount")]; a != "" {
			v, err := strconv.ParseInt(a, 10, 64)
			require.NoError(t, err)
			csvAttempt[rr[col("order_id")]] = v
		}
	}
	require.Len(t, recs, 1+len(rows))
	require.Equal(t, listTotal, csvTotal)
	require.Equal(t, listAttempt, csvAttempt)
	require.EqualValues(t, 1, e.scalar(t, `SELECT count(*) FROM audit_log WHERE action = 'SALES_EXPORT' AND details->>'rows' = '7'`))

	// ----- an export that fails part-way is an error, never a short file with a 200; nothing is audited -----
	m.salesExportRow = func(n int) error {
		if n == 3 {
			return errors.New("connection lost")
		}
		return nil
	}
	rec = httptest.NewRecorder()
	e.h.ServeHTTP(rec, req)
	require.Equal(t, 500, rec.Code)
	require.Contains(t, rec.Header().Get("Content-Type"), "application/json")
	require.NotContains(t, rec.Body.String(), "order_code")
	require.Contains(t, rec.Body.String(), `"INTERNAL"`)
	require.EqualValues(t, 1, e.scalar(t, `SELECT count(*) FROM audit_log WHERE action = 'SALES_EXPORT'`))
	m.salesExportRow = nil
	require.Empty(t, m.salesExports) // the failed build gave its slot back

	// ----- at most SalesExportConcurrency exports at once: the next is told to come back, and is not audited -----
	require.Equal(t, 2, cap(m.salesExports))
	m.salesExports <- struct{}{}
	m.salesExports <- struct{}{}
	rec = httptest.NewRecorder()
	e.h.ServeHTTP(rec, req)
	require.Equal(t, 503, rec.Code, rec.Body.String())
	require.Equal(t, "10", rec.Header().Get("Retry-After"))
	require.Contains(t, rec.Header().Get("Content-Type"), "application/json")
	require.Contains(t, rec.Body.String(), `"EXPORT_BUSY"`)
	require.EqualValues(t, 1, e.scalar(t, `SELECT count(*) FROM audit_log WHERE action = 'SALES_EXPORT'`))
	require.Len(t, m.salesExports, 2) // a refused export takes nothing and frees nothing
	<-m.salesExports
	rec = httptest.NewRecorder() // one slot free: served, and the slot comes back
	e.h.ServeHTTP(rec, req)
	require.Equal(t, 200, rec.Code, rec.Body.String())
	require.Equal(t, strconv.Itoa(rec.Body.Len()), rec.Header().Get("Content-Length"))
	require.Len(t, m.salesExports, 1)
	<-m.salesExports
	require.EqualValues(t, 2, e.scalar(t, `SELECT count(*) FROM audit_log WHERE action = 'SALES_EXPORT'`))
	// a result that grows past the cap after the count is refused too, not cut
	m.salesExportMax = 6
	big := e.api("GET", "/v1/admin/sales/export.csv?"+december, nil)
	require.Equal(t, 422, big.code, big.raw)
	require.Equal(t, "EXPORT_TOO_LARGE", big.errCode())
	require.EqualValues(t, 2, e.scalar(t, `SELECT count(*) FROM audit_log WHERE action = 'SALES_EXPORT'`))
	require.Empty(t, m.salesExports)
}

func uniq(in []string) map[string]bool {
	out := map[string]bool{}
	for _, v := range in {
		out[v] = true
	}
	return out
}

func sum(m map[string]int64) int64 {
	var n int64
	for _, v := range m {
		n += v
	}
	return n
}
