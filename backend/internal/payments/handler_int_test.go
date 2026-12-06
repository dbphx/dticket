//go:build int

package payments

// Attempt creation, IPN / return / mock pay page over HTTP, and the payment.query / refund.execute workers.

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/dticket/backend/internal/jobs"
)

func TestPaymentsHTTP(t *testing.T) {
	e := startEnv(t)
	t.Cleanup(func() { e.healthy(t) })

	t.Run("TestCreateAttemptReturnsSamePayURL", func(t *testing.T) {
		s := seedShow(t, e.pool, 100)
		o := e.newOrder(t, s, 2)
		r1 := e.pay(o, "p1", "MOCK")
		require.Equal(t, 200, r1.Code, r1.Body.String())
		var a1 attemptResp
		require.NoError(t, json.Unmarshal(r1.Body.Bytes(), &a1))
		require.NotEmpty(t, a1.AttemptID)
		require.Equal(t, "1000000", a1.Amount)
		require.Contains(t, r1.Body.String(), `"amount":"1000000"`)
		require.Equal(t, "https://shop.example/v1/payments/mock/pay?ref="+e.attemptRow(t, a1.AttemptID).ref, a1.PayURL)
		var holdExp time.Time
		require.NoError(t, e.pool.QueryRow(bg, `SELECT expires_at FROM hold WHERE id = $1`, o.hold).Scan(&holdExp))
		require.WithinDuration(t, holdExp, a1.ExpiresAt, time.Millisecond)

		// same key → replay; another key, same method, attempt still PENDING → the same attempt
		r2 := e.pay(o, "p1", "MOCK")
		require.Equal(t, 200, r2.Code)
		require.JSONEq(t, r1.Body.String(), r2.Body.String())
		r3 := e.pay(o, "p2", "MOCK")
		require.Equal(t, 200, r3.Code, r3.Body.String())
		var a3 attemptResp
		require.NoError(t, json.Unmarshal(r3.Body.Bytes(), &a3))
		require.Equal(t, a1.AttemptID, a3.AttemptID)
		require.Equal(t, a1.PayURL, a3.PayURL)
		require.Equal(t, 1, e.count(t, `SELECT count(*) FROM payment_attempt WHERE order_id = $1`, o.id))
		require.Equal(t, 1, e.count(t, `SELECT count(*) FROM job WHERE queue = 'payment.query' AND dedupe_key = $1`, a1.AttemptID+":1"))
		require.Equal(t, 1, e.count(t, `SELECT count(*) FROM orders WHERE id = $1 AND pricing_locked`, o.id))

		// the order view lists the attempt
		g := e.do(http.MethodGet, "/v1/me/orders/"+o.id, "", map[string]string{"Authorization": o.b.auth})
		require.Equal(t, 200, g.Code)
		var v struct {
			Payments []struct{ AttemptID, Method, Status, PayURL string } `json:"payments"`
		}
		require.NoError(t, json.Unmarshal(g.Body.Bytes(), &v))
		require.Len(t, v.Payments, 1)
		require.Equal(t, a1.AttemptID, v.Payments[0].AttemptID)
		require.Equal(t, "MOCK", v.Payments[0].Method)
		require.Equal(t, "PENDING", v.Payments[0].Status)

		// errors
		r := e.pay(o, "p3", "ZALOPAY")
		require.Equal(t, http.StatusUnprocessableEntity, r.Code, r.Body.String())
		require.Contains(t, r.Body.String(), "PAYMENT_METHOD_UNAVAILABLE")
		r = e.do(http.MethodPost, "/v1/me/orders/"+o.id+"/payments", `{"method":"MOCK"}`, map[string]string{"Authorization": o.b.auth})
		require.Equal(t, http.StatusBadRequest, r.Code)
		other := e.buyer(t)
		r = e.do(http.MethodPost, "/v1/me/orders/"+o.id+"/payments", `{"method":"MOCK"}`,
			map[string]string{"Authorization": other.auth, "Idempotency-Key": "x"})
		require.Equal(t, http.StatusNotFound, r.Code, r.Body.String())
	})

	t.Run("TestAttemptHoldAboutToExpire", func(t *testing.T) {
		s := seedShow(t, e.pool, 100)
		o := e.newOrder(t, s, 1)
		_, err := e.pool.Exec(bg, `UPDATE hold SET expires_at = now() + interval '20 seconds' WHERE id = $1`, o.hold)
		require.NoError(t, err)
		r := e.pay(o, "late", "MOCK")
		require.Equal(t, http.StatusConflict, r.Code, r.Body.String())
		require.Contains(t, r.Body.String(), "HOLD_ABOUT_TO_EXPIRE")
		require.Equal(t, 0, e.count(t, `SELECT count(*) FROM payment_attempt WHERE order_id = $1`, o.id))

		// not payable any more
		o2 := e.newOrder(t, s, 1)
		c := e.do(http.MethodPost, "/v1/me/orders/"+o2.id+"/cancel", "", map[string]string{"Authorization": o2.b.auth, "Idempotency-Key": "c"})
		require.Equal(t, 200, c.Code)
		r = e.pay(o2, "after-cancel", "MOCK")
		require.Equal(t, http.StatusConflict, r.Code)
		require.Contains(t, r.Body.String(), "ORDER_NOT_PENDING")
	})

	t.Run("TestMockFlowEndToEnd", func(t *testing.T) {
		s := seedShow(t, e.pool, 100)
		o := e.newOrder(t, s, 1)
		r := e.pay(o, "e2e", "MOCK")
		require.Equal(t, 200, r.Code, r.Body.String())
		var a attemptResp
		require.NoError(t, json.Unmarshal(r.Body.Bytes(), &a))
		u, err := url.Parse(a.PayURL)
		require.NoError(t, err)

		page := e.do(http.MethodGet, u.RequestURI(), "", nil)
		require.Equal(t, 200, page.Code, page.Body.String())
		require.Equal(t, "default-src 'none'; form-action 'self'; style-src 'unsafe-inline'", page.Header().Get("Content-Security-Policy"))
		require.Contains(t, page.Header().Get("Content-Type"), "text/html")
		html := page.Body.String()
		require.Contains(t, html, `action="/v1/payments/mock/ipn"`)
		require.NotContains(t, html, "<script")
		// submit the "Pay" form as the browser would
		form := formFields(t, html, "SUCCESS")
		ipn := e.ipn(form)
		require.Equal(t, http.StatusSeeOther, ipn.Code, ipn.Body.String())
		require.Equal(t, "/payment-result?orderId="+o.id, ipn.Header().Get("Location"))

		g := e.do(http.MethodGet, "/v1/me/orders/"+o.id, "", map[string]string{"Authorization": o.b.auth})
		require.Equal(t, 200, g.Code)
		require.Contains(t, g.Body.String(), `"status":"PAID"`)
		require.Contains(t, g.Body.String(), `"status":"SUCCEEDED"`)

		// unknown ref → 404 page; the page of a paid attempt still renders (nothing to pay: buttons gone)
		require.Equal(t, http.StatusNotFound, e.do(http.MethodGet, "/v1/payments/mock/pay?ref=NOPE", "", nil).Code)
	})

	// GO-API-139: the browser comes back to the allowed origin the buyer started on; an origin outside
	// PAYMENT_RETURN_ORIGINS gets the public base (no open redirect)
	t.Run("TestReturnURLFollowsAllowedOrigin", func(t *testing.T) {
		s := seedShow(t, e.pool, 100)
		payWith := func(o order, key, method string, h map[string]string) attemptResp {
			h["Authorization"], h["Idempotency-Key"] = o.b.auth, key
			r := e.do(http.MethodPost, "/v1/me/orders/"+o.id+"/payments", `{"method":"`+method+`"}`, h)
			require.Equal(t, 200, r.Code, r.Body.String())
			var a attemptResp
			require.NoError(t, json.Unmarshal(r.Body.Bytes(), &a))
			return a
		}
		returnURL := func(payURL string) string {
			u, err := url.Parse(payURL)
			require.NoError(t, err)
			q := u.Query()
			require.Equal(t, hmac512(vnpHashData(q)), q.Get("vnp_SecureHash")) // still signed over the chosen URL
			return q.Get("vnp_ReturnUrl")
		}
		a := payWith(e.newOrder(t, s, 1), "o1", "VNPAY", map[string]string{"Origin": "http://localhost:8080"})
		require.Equal(t, "http://localhost:8080/v1/payments/vnpay/return", returnURL(a.PayURL))
		a = payWith(e.newOrder(t, s, 1), "o2", "VNPAY", map[string]string{"Referer": "http://localhost:8080/checkout"})
		require.Equal(t, "http://localhost:8080/v1/payments/vnpay/return", returnURL(a.PayURL))
		a = payWith(e.newOrder(t, s, 1), "o3", "VNPAY", map[string]string{"Origin": "https://evil.example"})
		require.Equal(t, "https://shop.example/v1/payments/vnpay/return", returnURL(a.PayURL))
		a = payWith(e.newOrder(t, s, 1), "o4", "VNPAY", map[string]string{"Origin": "http://localhost:9999"})
		require.Equal(t, "https://shop.example/v1/payments/vnpay/return", returnURL(a.PayURL))
		a = payWith(e.newOrder(t, s, 1), "o5", "VNPAY", map[string]string{})
		require.Equal(t, "https://shop.example/v1/payments/vnpay/return", returnURL(a.PayURL))
		a = payWith(e.newOrder(t, s, 1), "o6", "MOCK", map[string]string{"Origin": "http://localhost:8080"})
		require.True(t, strings.HasPrefix(a.PayURL, "http://localhost:8080/v1/payments/mock/pay?ref="), a.PayURL)
	})

	t.Run("TestVNPayReturnAndIPN", func(t *testing.T) {
		s := seedShow(t, e.pool, 100)
		o := e.newOrder(t, s, 1)
		r := e.pay(o, "vnp", "VNPAY")
		require.Equal(t, 200, r.Code, r.Body.String())
		var a attemptResp
		require.NoError(t, json.Unmarshal(r.Body.Bytes(), &a))
		require.True(t, strings.HasPrefix(a.PayURL, "https://sandbox.vnpayment.vn/paymentv2/vpcpay.html?"), a.PayURL)
		ar := e.attemptRow(t, a.AttemptID)
		q := url.Values{"vnp_Amount": {"50000000"}, "vnp_BankCode": {"NCB"}, "vnp_CardType": {"ATM"},
			"vnp_OrderInfo": {"Thanh toan"}, "vnp_PayDate": {"20261125103500"}, "vnp_ResponseCode": {"00"},
			"vnp_TmnCode": {"DTICKET1"}, "vnp_TransactionNo": {"777"}, "vnp_TransactionStatus": {"00"}, "vnp_TxnRef": {ar.ref}}
		q.Set("vnp_SecureHash", hmac512(vnpHashData(q)))

		// return URL: verified, but its data changes nothing; the gateway query (unreachable here) fails → the
		// order stays PENDING_PAYMENT, the browser still goes to the result page
		ret := e.do(http.MethodGet, "/v1/payments/vnpay/return?"+q.Encode(), "", nil)
		require.Equal(t, http.StatusFound, ret.Code, ret.Body.String())
		require.Equal(t, "/payment-result?orderId="+o.id, ret.Header().Get("Location"))
		require.Equal(t, "PENDING_PAYMENT", e.orderStatus(t, o.id))
		require.Equal(t, "PENDING", e.attemptRow(t, a.AttemptID).status)
		require.Equal(t, 1, e.count(t, `SELECT count(*) FROM payment_callback_log WHERE provider = 'VNPAY' AND provider_ref = $1
            AND channel = 'RETURN' AND outcome = 'ERROR' AND signature_valid`, ar.ref))
		// the IPN pays; repeated → already confirmed (02)
		ipn := e.do(http.MethodGet, "/v1/payments/vnpay/ipn?"+q.Encode(), "", nil)
		require.JSONEq(t, `{"RspCode":"00","Message":"Confirm Success"}`, ipn.Body.String())
		require.Equal(t, "PAID", e.orderStatus(t, o.id))
		require.Equal(t, "IPN", e.str(t, `SELECT result_source FROM payment_attempt WHERE id = $1`, a.AttemptID))
		require.Equal(t, "NCB/ATM", e.str(t, `SELECT payer_fingerprint FROM payment_attempt WHERE id = $1`, a.AttemptID))
		ipn = e.do(http.MethodGet, "/v1/payments/vnpay/ipn?"+q.Encode(), "", nil)
		require.Equal(t, 200, ipn.Code)
		require.JSONEq(t, `{"RspCode":"02","Message":"Order already confirmed"}`, ipn.Body.String())
		// tampered → 97, logged
		bad := cloneValues(q)
		bad.Set("vnp_Amount", "100")
		ipn = e.do(http.MethodGet, "/v1/payments/vnpay/ipn?"+bad.Encode(), "", nil)
		require.JSONEq(t, `{"RspCode":"97","Message":"Invalid signature"}`, ipn.Body.String())
		require.Equal(t, 4, e.count(t, `SELECT count(*) FROM payment_callback_log WHERE provider = 'VNPAY' AND provider_ref = $1`, ar.ref))
		// unknown reference
		nf := url.Values{"vnp_Amount": {"100"}, "vnp_ResponseCode": {"00"}, "vnp_TmnCode": {"DTICKET1"},
			"vnp_TransactionStatus": {"00"}, "vnp_TxnRef": {"UNKNOWNREF"}}
		nf.Set("vnp_SecureHash", hmac512(vnpHashData(nf)))
		ipn = e.do(http.MethodGet, "/v1/payments/vnpay/ipn?"+nf.Encode(), "", nil)
		require.JSONEq(t, `{"RspCode":"01","Message":"Order not found"}`, ipn.Body.String())
		require.Equal(t, http.StatusNotFound, e.do(http.MethodGet, "/v1/payments/zalopay/ipn", "", nil).Code)
	})

	t.Run("TestReturnQueriesGateway", func(t *testing.T) {
		s := seedShow(t, e.pool, 100)
		o := e.newOrder(t, s, 1)
		a := e.attempt(t, o)
		ret := func(oc Outcome) *httptest.ResponseRecorder {
			return e.do(http.MethodGet, "/v1/payments/mock/return?"+e.mock.SignForm(a.ref, oc, a.amount, "TX-RET").Encode(), "", nil)
		}
		// the return says success, the gateway query says PENDING → nothing changes
		r := ret(OutcomeSuccess)
		require.Equal(t, http.StatusFound, r.Code, r.Body.String())
		require.Equal(t, "/payment-result?orderId="+o.id, r.Header().Get("Location"))
		require.Equal(t, "PENDING_PAYMENT", e.orderStatus(t, o.id))
		require.Equal(t, "PENDING", e.attemptRow(t, a.id).status)
		// a FAILED return is not a failure either (never counts toward the 5-failure cancel)
		require.Equal(t, http.StatusFound, ret(OutcomeFailed).Code)
		require.Equal(t, "PENDING", e.attemptRow(t, a.id).status)
		// a forged return → 400
		bad := e.mock.SignForm(a.ref, OutcomeSuccess, a.amount, "TX-RET")
		bad.Set("amount", "1")
		require.Equal(t, http.StatusBadRequest, e.do(http.MethodGet, "/v1/payments/mock/return?"+bad.Encode(), "", nil).Code)
		// the gateway query says success → PAID, source RETURN_QUERY
		e.mock.SetResult(VerifiedResult{ProviderRef: a.ref, ProviderTxnID: "TX-RQ", Outcome: OutcomeSuccess})
		require.Equal(t, http.StatusFound, ret(OutcomeSuccess).Code)
		require.Equal(t, "PAID", e.orderStatus(t, o.id))
		require.Equal(t, "RETURN_QUERY", e.str(t, `SELECT result_source FROM payment_attempt WHERE id = $1`, a.id))
	})

	t.Run("TestSignatureBurstAndRawLog", func(t *testing.T) {
		require.Equal(t, 2, e.count(t, `SELECT count(*) FROM payment_method_config WHERE method IN ('VNPAY','MOMO') AND enabled`))
		forged := func(extra string) *httptest.ResponseRecorder {
			f := e.mock.SignForm("FORGEDREF", OutcomeSuccess, 1, "TX")
			f.Set("sig", strings.Repeat("ab", 32))
			if extra != "" {
				f.Set("junk", extra)
			}
			return e.ipn(f)
		}
		burst := func() int {
			return e.count(t, `SELECT count(*) FROM payment_incident WHERE type = 'SIGNATURE_FAILURE_BURST' AND details->>'provider' = 'MOCK'`)
		}
		n := e.count(t, `SELECT count(*) FROM payment_callback_log WHERE provider = 'MOCK' AND outcome = 'REJECTED_SIGNATURE'`)
		for ; n < signatureBurst; n++ {
			require.Equal(t, http.StatusBadRequest, forged("").Code)
		}
		require.Equal(t, 0, burst(), "exactly %d rejections: no burst yet", signatureBurst)
		// the 11th, with a large payload: burst incident, payload stored truncated
		require.Equal(t, http.StatusBadRequest, forged(strings.Repeat("x", 10_000)).Code)
		require.Equal(t, 1, burst())
		require.LessOrEqual(t, e.count(t, `SELECT max(length(payload::text)) FROM payment_callback_log WHERE provider = 'MOCK'
            AND outcome = 'REJECTED_SIGNATURE'`), 4096+64)
		require.Equal(t, http.StatusBadRequest, forged("").Code)
		require.Equal(t, 1, burst(), "one incident per window")

		// an unreadable body is logged raw
		r := e.do(http.MethodPost, "/v1/payments/mock/ipn", "not json{", map[string]string{"Content-Type": "application/json"})
		require.Equal(t, http.StatusBadRequest, r.Code)
		require.Equal(t, 1, e.count(t, `SELECT count(*) FROM payment_callback_log WHERE payload->>'_raw' = 'not json{'
            AND outcome = 'REJECTED_SIGNATURE'`))
	})

	t.Run("TestQueryWorkerPaysWithoutIPN", func(t *testing.T) {
		s := seedShow(t, e.pool, 100)
		o := e.newOrder(t, s, 1)
		a := e.attempt(t, o)
		payload := e.str(t, `SELECT payload::text FROM job WHERE dedupe_key = $1`, a.id+":1")
		// the gateway knows nothing yet: still PENDING, the next query (+5m) is chained
		require.NoError(t, e.svc.HandleQuery(bg, json.RawMessage(payload)))
		require.Equal(t, "PENDING_PAYMENT", e.orderStatus(t, o.id))
		require.Equal(t, 1, e.count(t, `SELECT query_count FROM payment_attempt WHERE id = $1`, a.id))
		require.Equal(t, 1, e.count(t, `SELECT count(*) FROM job WHERE queue = 'payment.query' AND dedupe_key = $1
            AND run_at BETWEEN (SELECT created_at FROM payment_attempt WHERE id = $2) + interval '299 seconds'
                           AND (SELECT created_at FROM payment_attempt WHERE id = $2) + interval '301 seconds'`, a.id+":2", a.id))
		// the money arrived, no IPN: the next query pays the order
		e.mock.SetResult(VerifiedResult{ProviderRef: a.ref, ProviderTxnID: "TX-Q", Outcome: OutcomeSuccess})
		payload2 := e.str(t, `SELECT payload::text FROM job WHERE dedupe_key = $1`, a.id+":2")
		require.NoError(t, e.svc.HandleQuery(bg, json.RawMessage(payload2)))
		require.Equal(t, "PAID", e.orderStatus(t, o.id))
		require.Equal(t, "QUERY", e.str(t, `SELECT result_source FROM payment_attempt WHERE id = $1`, a.id))
		require.Equal(t, 0, e.count(t, `SELECT count(*) FROM job WHERE dedupe_key = $1`, a.id+":3"))
		// a stale job for a final attempt is a no-op
		require.NoError(t, e.svc.HandleQuery(bg, json.RawMessage(payload)))

		// QueryPending (hold expiry step 1) also pays
		o2 := e.newOrder(t, s, 1)
		a2 := e.attempt(t, o2)
		e.mock.SetResult(VerifiedResult{ProviderRef: a2.ref, ProviderTxnID: "TX-Q2", Outcome: OutcomeSuccess})
		_, err := e.pool.Exec(bg, `UPDATE hold SET expires_at = now() - interval '5 seconds' WHERE id = $1`, o2.hold)
		require.NoError(t, err)
		res, err := e.osvc.OnHoldExpiring(bg, o2.hold)
		require.NoError(t, err)
		require.Equal(t, "SKIP_RELEASE", res)
		require.Equal(t, "PAID", e.orderStatus(t, o2.id))
	})

	t.Run("TestRefundWorkerIdempotent", func(t *testing.T) {
		s := seedShow(t, e.pool, 100)
		o := e.newOrder(t, s, 1)
		a := e.attempt(t, o)
		c := e.do(http.MethodPost, "/v1/me/orders/"+o.id+"/cancel", "", map[string]string{"Authorization": o.b.auth, "Idempotency-Key": "c"})
		require.Equal(t, 200, c.Code)
		out, err := e.svc.Apply(bg, success(a, SourceIPN))
		require.NoError(t, err)
		require.Equal(t, Refunded, out)
		var refundID string
		require.NoError(t, e.pool.QueryRow(bg, `SELECT id::text FROM refund WHERE payment_attempt_id = $1`, a.id).Scan(&refundID))
		payload := e.str(t, `SELECT payload::text FROM job WHERE dedupe_key = $1`, "refund:"+refundID)

		// the gateway refunds but the answer is lost (timeout); the retry queries first and finds it done
		fp := &flakyRefund{Mock: NewMock(mockSecret, "https://shop.example")}
		svc := NewService(e.pool, e.log, fp)
		err = svc.HandleRefund(bg, json.RawMessage(payload))
		require.Error(t, err)
		require.Equal(t, "FAILED", e.str(t, `SELECT status::text FROM refund WHERE id = $1`, refundID))
		require.NoError(t, svc.HandleRefund(bg, json.RawMessage(payload)))
		require.Equal(t, "SUCCEEDED", e.str(t, `SELECT status::text FROM refund WHERE id = $1`, refundID))
		require.Equal(t, int32(1), fp.refunds.Load())
		require.Equal(t, int32(1), fp.queries.Load())
		require.Equal(t, 1, e.count(t, `SELECT attempt_count FROM refund WHERE id = $1`, refundID))
		require.Equal(t, 1, e.count(t, `SELECT count(*) FROM outbox WHERE type = 'refund.completed' AND payload->>'refundId' = $1`, refundID))
		require.Equal(t, 1, e.count(t, `SELECT count(*) FROM refund WHERE id = $1 AND completed_at IS NOT NULL
            AND provider_refund_txn_id IS NOT NULL`, refundID))
		// done: running again changes nothing
		require.NoError(t, svc.HandleRefund(bg, json.RawMessage(payload)))
		require.Equal(t, int32(1), fp.refunds.Load())

		// a permanent refusal → MANUAL_REQUIRED + incident REFUND_FAILED
		o2 := e.newOrder(t, s, 1)
		a2 := e.attempt(t, o2)
		c = e.do(http.MethodPost, "/v1/me/orders/"+o2.id+"/cancel", "", map[string]string{"Authorization": o2.b.auth, "Idempotency-Key": "c"})
		require.Equal(t, 200, c.Code)
		_, err = e.svc.Apply(bg, success(a2, SourceIPN))
		require.NoError(t, err)
		var r2 string
		require.NoError(t, e.pool.QueryRow(bg, `SELECT id::text FROM refund WHERE payment_attempt_id = $1`, a2.id).Scan(&r2))
		perm := NewService(e.pool, e.log, &refusingRefund{Mock: NewMock(mockSecret, "https://shop.example")})
		require.NoError(t, perm.HandleRefund(bg, json.RawMessage(`{"refundId":"`+r2+`"}`)))
		require.Equal(t, "MANUAL_REQUIRED", e.str(t, `SELECT status::text FROM refund WHERE id = $1`, r2))
		require.Equal(t, 1, e.count(t, `SELECT count(*) FROM payment_incident WHERE type = 'REFUND_FAILED' AND order_id = $1`, o2.id))
	})

	t.Run("TestRefundStalledAndMismatchFull", func(t *testing.T) {
		s := seedShow(t, e.pool, 100)
		o := e.newOrder(t, s, 1)
		a := e.attempt(t, o)
		c := e.do(http.MethodPost, "/v1/me/orders/"+o.id+"/cancel", "", map[string]string{"Authorization": o.b.auth, "Idempotency-Key": "c"})
		require.Equal(t, 200, c.Code)
		_, err := e.svc.Apply(bg, success(a, SourceIPN))
		require.NoError(t, err)
		var rid string
		require.NoError(t, e.pool.QueryRow(bg, `SELECT id::text FROM refund WHERE payment_attempt_id = $1`, a.id).Scan(&rid))
		down := NewService(e.pool, e.log, &downGateway{Mock: NewMock(mockSecret, "https://shop.example")})
		payload := json.RawMessage(`{"refundId":"` + rid + `"}`)
		// GO-API-127: a gateway failure reschedules the job (jobs.ErrRetryAt, no job attempt used) instead of
		// failing it, so the job never runs out of attempts on a gateway outage
		var retry jobs.ErrRetryAt
		require.ErrorAs(t, down.HandleRefund(bg, payload), &retry) // the call fails
		require.ErrorAs(t, down.HandleRefund(bg, payload), &retry) // the query before re-calling fails
		require.Equal(t, 0, e.count(t, `SELECT count(*) FROM payment_incident WHERE type = 'REFUND_STALLED' AND details->>'refundId' = $1`, rid))
		// even on the job's last attempt: still a reschedule; REFUND_STALLED comes from the failures in a row
		// (recovery_int_test.go TestRefundBacksOffWhileGatewayDown)
		_, err = e.pool.Exec(bg, `UPDATE job SET attempts = max_attempts WHERE dedupe_key = $1`, "refund:"+rid)
		require.NoError(t, err)
		require.ErrorAs(t, down.HandleRefund(bg, payload), &retry)
		require.Equal(t, "FAILED", e.str(t, `SELECT status::text FROM refund WHERE id = $1`, rid))
		require.Equal(t, 0, e.count(t, `SELECT count(*) FROM payment_incident WHERE type = 'REFUND_STALLED' AND details->>'refundId' = $1`, rid))

		// an approved AMOUNT_MISMATCH refund returns everything received: a full refund of that amount
		o2 := e.newOrder(t, s, 1)
		a2 := e.attempt(t, o2)
		r := e.ipn(e.mock.SignForm(a2.ref, OutcomeSuccess, a2.amount-1000, "TX-MM"))
		require.Equal(t, 200, r.Code)
		var r2 string
		require.NoError(t, e.pool.QueryRow(bg, `UPDATE refund SET status = 'APPROVED' WHERE payment_attempt_id = $1 RETURNING id::text`, a2.id).Scan(&r2))
		rec := &recordingRefund{Mock: NewMock(mockSecret, "https://shop.example")}
		require.NoError(t, NewService(e.pool, e.log, rec).HandleRefund(bg, json.RawMessage(`{"refundId":"`+r2+`"}`)))
		require.True(t, rec.last.Full)
		require.Equal(t, a2.amount-1000, rec.last.Amount)
		require.Equal(t, "SUCCEEDED", e.str(t, `SELECT status::text FROM refund WHERE id = $1`, r2))
	})

	// I-1: the hold expires, the buyer had paid at the gateway, the IPN is lost. The attempt is EXPIRED; the
	// payment.query chain, the return URL and the reconciliation still ask the gateway and take the late path.
	t.Run("TestExpiredAttemptQueriedLate", func(t *testing.T) {
		s := seedShow(t, e.pool, 2)
		o := e.newOrder(t, s, 1)
		a := e.attempt(t, o)
		e.expireWithAttempt(t, o, a)
		require.Equal(t, "EXPIRED", e.attemptRow(t, a.id).status)
		p1 := e.str(t, `SELECT payload::text FROM job WHERE dedupe_key = $1`, a.id+":1")
		// the gateway says pending: still asked, the next query is chained
		require.NoError(t, e.svc.HandleQuery(bg, json.RawMessage(p1)))
		require.Equal(t, 1, e.count(t, `SELECT count(*) FROM job WHERE dedupe_key = $1`, a.id+":2"))
		// the money arrived after expiry, no IPN: the next query reacquires the tickets, order PAID (late)
		e.mock.SetResult(VerifiedResult{ProviderRef: a.ref, ProviderTxnID: "TX-LATE", Outcome: OutcomeSuccess, Amount: a.amount})
		p2 := e.str(t, `SELECT payload::text FROM job WHERE dedupe_key = $1`, a.id+":2")
		require.NoError(t, e.svc.HandleQuery(bg, json.RawMessage(p2)))
		require.Equal(t, "PAID", e.orderStatus(t, o.id))
		require.Equal(t, "SUCCEEDED", e.attemptRow(t, a.id).status)
		require.Equal(t, "QUERY", e.str(t, `SELECT result_source FROM payment_attempt WHERE id = $1`, a.id))
		require.Equal(t, 1, e.count(t, `SELECT count(*) FROM outbox WHERE type = 'order.paid' AND payload->>'orderId' = $1
            AND (payload->>'late')::boolean`, o.id))
		require.Equal(t, 0, e.count(t, `SELECT count(*) FROM job WHERE dedupe_key = $1`, a.id+":3"))
		e.healthy(t)

		// no stock left when the late money arrives: LATE_PAYMENT refund, order stays EXPIRED
		o2 := e.newOrder(t, s, 1)
		a2 := e.attempt(t, o2)
		e.expireWithAttempt(t, o2, a2)
		e.attempt(t, e.newOrder(t, s, 1)) // the last ticket goes to someone else
		e.mock.SetResult(VerifiedResult{ProviderRef: a2.ref, ProviderTxnID: "TX-LATE2", Outcome: OutcomeSuccess, Amount: a2.amount})
		require.NoError(t, e.svc.HandleQuery(bg, json.RawMessage(e.str(t, `SELECT payload::text FROM job WHERE dedupe_key = $1`, a2.id+":1"))))
		require.Equal(t, "EXPIRED", e.orderStatus(t, o2.id))
		require.Equal(t, "SUCCEEDED", e.attemptRow(t, a2.id).status)
		require.Equal(t, 1, e.count(t, `SELECT count(*) FROM refund WHERE payment_attempt_id = $1 AND kind = 'LATE_PAYMENT'
            AND status = 'APPROVED'`, a2.id))
		e.healthy(t)

		// a FAILED answer for an EXPIRED attempt is recorded once (stays EXPIRED) and ends the chain
		s3 := seedShow(t, e.pool, 10)
		o3 := e.newOrder(t, s3, 1)
		a3 := e.attempt(t, o3)
		e.expireWithAttempt(t, o3, a3)
		e.mock.SetResult(VerifiedResult{ProviderRef: a3.ref, Outcome: OutcomeFailed, ResultCode: "24"})
		require.NoError(t, e.svc.HandleQuery(bg, json.RawMessage(e.str(t, `SELECT payload::text FROM job WHERE dedupe_key = $1`, a3.id+":1"))))
		require.Equal(t, "EXPIRED", e.attemptRow(t, a3.id).status)
		require.Equal(t, "QUERY", e.str(t, `SELECT result_source FROM payment_attempt WHERE id = $1`, a3.id))
		require.Equal(t, 0, e.count(t, `SELECT count(*) FROM job WHERE dedupe_key = $1`, a3.id+":2"))
		// now final: a later query job does not ask the gateway again
		q := e.count(t, `SELECT query_count FROM payment_attempt WHERE id = $1`, a3.id)
		require.NoError(t, e.svc.HandleQuery(bg, json.RawMessage(`{"attemptId":"`+a3.id+`","n":2}`)))
		require.Equal(t, q, e.count(t, `SELECT query_count FROM payment_attempt WHERE id = $1`, a3.id))

		// the return URL of an EXPIRED attempt queries the gateway too (source RETURN_QUERY)
		o4 := e.newOrder(t, s3, 1)
		a4 := e.attempt(t, o4)
		e.expireWithAttempt(t, o4, a4)
		e.mock.SetResult(VerifiedResult{ProviderRef: a4.ref, ProviderTxnID: "TX-RET-LATE", Outcome: OutcomeSuccess, Amount: a4.amount})
		r := e.do(http.MethodGet, "/v1/payments/mock/return?"+e.mock.SignForm(a4.ref, OutcomeSuccess, a4.amount, "TX-RET-LATE").Encode(), "", nil)
		require.Equal(t, http.StatusFound, r.Code, r.Body.String())
		require.Equal(t, "/payment-result?orderId="+o4.id, r.Header().Get("Location"))
		require.Equal(t, "PAID", e.orderStatus(t, o4.id))
		require.Equal(t, "RETURN_QUERY", e.str(t, `SELECT result_source FROM payment_attempt WHERE id = $1`, a4.id))
		e.healthy(t)
	})

	// I-2: a gateway create error answers 502 once; the same key again (the client kept it) is a definitive
	// 409 PAYMENT_ATTEMPT_FAILED, never 502 forever; a new key creates a new attempt.
	t.Run("TestCreateErrorThenSameKey", func(t *testing.T) {
		s := seedShow(t, e.pool, 10)
		o := e.newOrder(t, s, 1)
		gw := &createFailing{Mock: e.mock}
		gw.down.Store(true)
		svc := NewService(e.pool, e.log, gw)
		in := AttemptInput{OrderID: o.id, CustomerID: o.b.cid, Method: "MOCK", Key: "k-create-error"}
		_, err := svc.CreateAttempt(bg, in)
		var ae *apiError
		require.ErrorAs(t, err, &ae)
		require.Equal(t, http.StatusBadGateway, ae.Status)
		require.Equal(t, "PAYMENT_PROVIDER_UNAVAILABLE", ae.Code)
		id := e.str(t, `SELECT id::text FROM payment_attempt WHERE order_id = $1`, o.id)
		require.Equal(t, "FAILED", e.attemptRow(t, id).status)

		gw.down.Store(false) // even with the gateway back, the key's own attempt is spent
		for i := 0; i < 2; i++ {
			_, err = svc.CreateAttempt(bg, in)
			require.ErrorAs(t, err, &ae)
			require.Equal(t, http.StatusConflict, ae.Status)
			require.Equal(t, "PAYMENT_ATTEMPT_FAILED", ae.Code)
		}
		// over HTTP with the same key: 409, stored (a 4xx completes the key)
		r := e.pay(o, "k-create-error", "MOCK")
		require.Equal(t, http.StatusConflict, r.Code, r.Body.String())
		require.Contains(t, r.Body.String(), "PAYMENT_ATTEMPT_FAILED")
		// a new intent (new key) gets a new attempt
		r = e.pay(o, "k-after-error", "MOCK")
		require.Equal(t, http.StatusOK, r.Code, r.Body.String())
		require.Equal(t, 2, e.count(t, `SELECT count(*) FROM payment_attempt WHERE order_id = $1`, o.id))
	})

	// M-7: reusing a PENDING attempt of the same method puts the order's pricing back to that attempt's
	t.Run("TestReuseAttemptRestoresPricing", func(t *testing.T) {
		_, err := e.pool.Exec(bg, `UPDATE payment_method_config SET fee_bps = 200 WHERE method = 'VNPAY'`)
		require.NoError(t, err)
		t.Cleanup(func() { _, _ = e.pool.Exec(bg, `UPDATE payment_method_config SET fee_bps = 0 WHERE method = 'VNPAY'`) })
		s := seedShow(t, e.pool, 10)
		o := e.newOrder(t, s, 1)
		// the event passes the gateway fee to the buyer (fee snapshot of the order)
		_, err = e.pool.Exec(bg, `UPDATE orders SET pricing_snapshot = jsonb_set(pricing_snapshot, '{fees,passToCustomer}', 'true')
            WHERE id = $1`, o.id)
		require.NoError(t, err)
		total := func() (int64, int64) {
			var tot, fee int64
			require.NoError(t, e.pool.QueryRow(bg, `SELECT total_amount, payment_fee_amount FROM orders WHERE id = $1`, o.id).Scan(&tot, &fee))
			return tot, fee
		}
		m := e.attempt(t, o)
		mt, mf := total()
		require.Equal(t, m.amount, mt)
		r := e.pay(o, "reuse-vnp", "VNPAY")
		require.Equal(t, 200, r.Code, r.Body.String())
		vt, vf := total()
		require.Greater(t, vt, mt, "VNPAY carries a fee")
		require.Greater(t, vf, mf)
		// back to MOCK with a new key: the MOCK attempt is reused and the order is priced as it again
		r = e.pay(o, "reuse-mock", "MOCK")
		require.Equal(t, 200, r.Code, r.Body.String())
		var a attemptResp
		require.NoError(t, json.Unmarshal(r.Body.Bytes(), &a))
		require.Equal(t, m.id, a.AttemptID)
		require.Equal(t, strconv.FormatInt(m.amount, 10), a.Amount)
		gt, gf := total()
		require.Equal(t, mt, gt)
		require.Equal(t, mf, gf)
	})

	t.Run("TestWorkersRegistered", func(t *testing.T) {
		r := jobs.NewRunner(e.pool, e.log)
		e.svc.Register(r) // panics on a bad registration
	})
}

// formFields extracts the hidden fields of the form whose outcome is want from the mock pay page.
func formFields(t *testing.T, html, want string) url.Values {
	t.Helper()
	for _, f := range strings.Split(html, "<form")[1:] {
		f = f[:strings.Index(f, "</form>")]
		v := url.Values{}
		for _, in := range strings.Split(f, "<input")[1:] {
			name := attr(in, "name")
			if name != "" {
				v.Set(name, attr(in, "value"))
			}
		}
		if v.Get("outcome") == want {
			return v
		}
	}
	t.Fatalf("no %s form in %s", want, html)
	return nil
}

func attr(tag, name string) string {
	i := strings.Index(tag, name+`="`)
	if i < 0 {
		return ""
	}
	rest := tag[i+len(name)+2:]
	return rest[:strings.Index(rest, `"`)]
}

// flakyRefund: the first Refund reaches the gateway (recorded) but returns a network error.
type flakyRefund struct {
	*Mock
	refunds, queries atomic.Int32
}

func (f *flakyRefund) Refund(ctx context.Context, rq RefundReq) (RefundResult, error) {
	f.refunds.Add(1)
	if _, err := f.Mock.Refund(ctx, rq); err != nil {
		return RefundResult{}, err
	}
	return RefundResult{}, errors.New("read tcp: i/o timeout")
}

func (f *flakyRefund) QueryRefund(ctx context.Context, rq RefundReq) (RefundResult, error) {
	f.queries.Add(1)
	return f.Mock.QueryRefund(ctx, rq)
}

// refusingRefund: the gateway refuses the refund for good (e.g. past its refund window).
type refusingRefund struct{ *Mock }

func (r *refusingRefund) Refund(context.Context, RefundReq) (RefundResult, error) {
	return RefundResult{Status: RefundFailed, Permanent: true, ResultCode: "95", Message: "not refundable"}, nil
}

// downGateway: every refund call and query fails (gateway unreachable).
type downGateway struct{ *Mock }

func (d *downGateway) Refund(context.Context, RefundReq) (RefundResult, error) {
	return RefundResult{}, errors.New("dial tcp: connection refused")
}

func (d *downGateway) QueryRefund(context.Context, RefundReq) (RefundResult, error) {
	return RefundResult{}, errors.New("dial tcp: connection refused")
}

// recordingRefund keeps the last refund request.
type recordingRefund struct {
	*Mock
	last RefundReq
}

func (r *recordingRefund) Refund(ctx context.Context, rq RefundReq) (RefundResult, error) {
	r.last = rq
	return r.Mock.Refund(ctx, rq)
}

// createFailing: CreatePayment fails while down (gateway unreachable at creation).
type createFailing struct {
	*Mock
	down atomic.Bool
}

func (c *createFailing) CreatePayment(ctx context.Context, a Attempt) (string, error) {
	if c.down.Load() {
		return "", errors.New("dial tcp: connection refused")
	}
	return c.Mock.CreatePayment(ctx, a)
}
