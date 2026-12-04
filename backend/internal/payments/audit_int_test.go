//go:build int

package payments

import (
	"encoding/json"
	"net/http"
	"net/url"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/dticket/backend/internal/platform/auditlog"
	"github.com/dticket/backend/internal/platform/auditlog/auditlogtest"
	"github.com/dticket/backend/internal/ratelimit"
)

// GO-API-131 phase 2: one buy through the real order and payment handlers (the real guard, Postgres, the mock
// gateway), with the audit middleware mounted as cmd/commerce mounts it. The answers are what they were; the
// records name the order on every step, the IPN included; no body, token or signature is recorded.
func TestAuditRecordsOfABuy(t *testing.T) {
	e := startEnv(t)
	t.Cleanup(func() { e.healthy(t) })
	e.audit = auditlog.Middleware(auditlog.HTTPOptions{ClientIP: func(*http.Request) string { return "203.0.113.50" }})
	e.build(t)
	rec := auditlogtest.Capture(t, "commerce")

	s := seedShow(t, e.pool, 100)
	o := e.newOrder(t, s, 2) // POST /v1/me/orders → 201
	r := e.pay(o, "pay-audit-1", "MOCK")
	require.Equal(t, 200, r.Code, r.Body.String())
	var a attemptResp
	require.NoError(t, json.Unmarshal(r.Body.Bytes(), &a))
	require.Contains(t, a.PayURL, "/v1/payments/mock/pay?ref=", "the buyer still gets the whole pay URL")
	row := e.attemptRow(t, a.AttemptID)

	forged := url.Values{"ref": {row.ref}, "outcome": {"SUCCESS"}, "amount": {"1000000"}, "txn": {"TX-FORGED"}, "sig": {"FORGED-SIGNATURE-VALUE"}}
	require.Equal(t, 400, e.ipn(forged).Code)
	require.Equal(t, "PENDING_PAYMENT", e.orderStatus(t, o.id))
	good := e.mock.SignForm(row.ref, OutcomeSuccess, row.amount, "TX-AUDIT-1")
	ipn := e.ipn(good)
	require.Equal(t, 200, ipn.Code, ipn.Body.String())
	require.JSONEq(t, `{"result":"APPLIED"}`, ipn.Body.String())
	require.Equal(t, "PAID", e.orderStatus(t, o.id))
	// an order of another buyer is still not found, with the same answer as before
	other := e.buyer(t)
	nf := e.do(http.MethodPost, "/v1/me/orders/"+o.id+"/payments", `{"method":"MOCK"}`, map[string]string{"Authorization": other.auth, "Idempotency-Key": "pay-audit-2"})
	require.Equal(t, 404, nf.Code)
	require.Contains(t, nf.Body.String(), `"code":"ORDER_NOT_FOUND"`)

	https := rec.Wait(t, "http", 5)
	require.Len(t, https, 5)
	routes := []string{}
	for _, h := range https {
		routes = append(routes, h["method"].(string)+" "+h["route"].(string)+" "+h["status"].(string))
		require.Equal(t, "203.0.113.50", h["ip"])
		require.NotEmpty(t, h["requestId"])
		require.NotContains(t, h, "request")
		require.NotContains(t, h, "response")
	}
	require.Equal(t, []string{"POST /v1/me/orders 201", "POST /v1/me/orders/{id}/payments 200", "POST /v1/payments/{provider}/ipn 400",
		"POST /v1/payments/{provider}/ipn 200", "POST /v1/me/orders/{id}/payments 404"}, routes)
	create, pay, badIPN, okIPN, notFound := https[0], https[1], https[2], https[3], https[4]
	require.Equal(t, o.id, create["orderId"])
	require.Equal(t, o.b.cid, create["customerId"])
	require.Equal(t, s.ShowID, create["showId"])
	require.Len(t, create["idempotencyKeyHash"], 32)
	require.Equal(t, o.id, pay["orderId"])
	require.Equal(t, a.AttemptID, pay["attemptId"])
	require.Equal(t, o.b.cid, pay["customerId"])
	require.Equal(t, map[string]any{"method": "MOCK"}, pay["attrs"])
	require.NotContains(t, badIPN, "orderId", "a callback that did not verify names no order")
	require.Equal(t, o.id, okIPN["orderId"], "the order of the attempt Apply found for the reference")
	require.Equal(t, a.AttemptID, okIPN["attemptId"])
	require.NotContains(t, okIPN, "customerId", "the gateway is not a customer")
	require.Equal(t, "ORDER_NOT_FOUND", notFound["errorCode"])
	require.Equal(t, other.cid, notFound["customerId"])

	gws := rec.Wait(t, "gateway", 3)
	require.Len(t, gws, 3)
	gwCreate, gwBad, gwOK := gws[0], gws[1], gws[2]
	require.Equal(t, "create", gwCreate["operation"])
	require.Equal(t, "MOCK", gwCreate["provider"])
	require.Equal(t, "SUCCESS", gwCreate["status"])
	require.Equal(t, o.id, gwCreate["orderId"])
	require.Equal(t, a.AttemptID, gwCreate["attemptId"])
	require.Equal(t, row.ref, gwCreate["providerRef"])
	require.Equal(t, o.b.cid, gwCreate["customerId"], "made inside the buyer's request")
	require.Equal(t, map[string]any{"payUrl": "https://shop.example/v1/payments/mock/pay"}, gwCreate["response"])
	require.Equal(t, "ipn", gwBad["operation"])
	require.Equal(t, false, gwBad["signatureValid"])
	require.Equal(t, "REJECTED_SIGNATURE", gwBad["status"])
	require.Equal(t, row.ref, gwBad["providerRef"])
	require.Equal(t, "ipn", gwOK["operation"])
	require.Equal(t, true, gwOK["signatureValid"])
	require.Equal(t, "APPLIED", gwOK["status"])
	require.Equal(t, "SUCCESS", gwOK["resultCode"])
	require.Equal(t, "TX-AUDIT-1", gwOK["providerTxnId"])
	require.Equal(t, o.id, gwOK["orderId"])
	require.Equal(t, a.AttemptID, gwOK["attemptId"])
	require.Equal(t, map[string]any{"ref": row.ref, "outcome": "SUCCESS", "amount": "1000000", "txn": "TX-AUDIT-1"}, gwOK["request"])

	token := strings.TrimPrefix(o.b.auth, "Bearer ")
	for _, r := range rec.Raw() {
		v := string(r.Value)
		for _, secret := range []string{token, "FORGED-SIGNATURE-VALUE", good.Get("sig"), "pay-audit-1", `"items"`, "ticketTypeId", "pricing"} {
			require.NotContains(t, v, secret)
		}
	}
	// every record of the order has the order as its key: one partition, in order
	for _, r := range rec.Raw() {
		var m map[string]any
		require.NoError(t, json.Unmarshal(r.Value, &m))
		if m["orderId"] == o.id {
			require.Equal(t, o.id, string(r.Key))
		}
	}
}

// GO-API-131 review I1: a customer hammering GET /v1/me/orders/{id} (the result page's poll, 2 a second) is
// refused by the real rate limiter behind the real auth, through the server stack as cmd/commerce builds it.
// The poll itself leaves no http record; each refusal leaves one limit record that says who and from where,
// keyed by the customer (never an empty key), and a flood of them is capped per rule.
func TestOrderPollOverItsLimitIsAudited(t *testing.T) {
	e := startEnv(t)
	t.Cleanup(func() { e.healthy(t) })
	e.audit = auditlog.Middleware(auditlog.HTTPOptions{ClientIP: func(*http.Request) string { return "203.0.113.60" }})
	e.limiter = ratelimit.New(e.rdb, e.log)
	e.build(t)
	s := seedShow(t, e.pool, 10)
	o := e.newOrder(t, s, 1)
	rec := auditlogtest.Capture(t, "commerce")
	before := auditlog.Dropped(auditlog.ReasonLimitCapped)

	codes := map[int]int{}
	var refusal string
	started := time.Now()
	for i := 0; i < 120; i++ {
		r := e.do(http.MethodGet, "/v1/me/orders/"+o.id, "", map[string]string{"Authorization": o.b.auth, "X-Device-Hash": "poller-device",
			"X-Request-Id": "attacker-chosen-id"})
		codes[r.Code]++
		if r.Code == 429 {
			refusal = r.Body.String()
		}
	}
	require.GreaterOrEqual(t, codes[200], 2, "the burst passes: %v", codes)
	require.Greater(t, codes[429], 100, "%v", codes)
	require.Equal(t, 120, codes[200]+codes[429])
	require.Contains(t, refusal, `"code":"RATE_LIMITED"`)

	lims := rec.Wait(t, "limit", 1)
	l := lims[0]
	require.Equal(t, "rate_limit", l["rule"])
	require.Equal(t, "REFUSED", l["status"])
	require.Equal(t, "RATE_LIMITED", l["errorCode"])
	require.Equal(t, map[string]any{"limit": "order.get"}, l["attrs"])
	require.Equal(t, o.b.cid, l["customerId"])
	require.Equal(t, "203.0.113.60", l["ip"])
	require.Equal(t, "poller-device", l["deviceHash"])
	require.NotEmpty(t, l["requestId"])
	require.NotEqual(t, "attacker-chosen-id", l["requestId"])
	time.Sleep(50 * time.Millisecond)
	require.Empty(t, rec.Records(t, "http"), "the poll is not an http record, refused or not")
	// What was not capped was taken, what was capped is counted: together, every refusal. The bucket holds the
	// cap and refills at the cap a second, so the number taken is bounded by the time the loop took.
	capped := int(auditlog.Dropped(auditlog.ReasonLimitCapped) - before)
	require.Greater(t, capped, 0, "more refusals in a burst than the cap")
	n := len(rec.Wait(t, "limit", codes[429]-capped))
	require.Equal(t, codes[429], n+capped)
	elapsed := time.Since(started).Seconds()
	require.LessOrEqual(t, float64(n), float64(auditlog.DefaultLimitPerRule)*(1+elapsed)+1, "taken: the burst and the refill of %.2f s", elapsed)
	for _, r := range rec.Raw() {
		require.Equal(t, o.b.cid, string(r.Key))
	}
}
