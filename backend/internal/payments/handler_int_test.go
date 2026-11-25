//go:build int

package payments

// Attempt creation, IPN / return / mock pay page over HTTP, and the payment.query / refund.execute workers.

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/url"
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

		// return URL: verified, Apply'd, redirected to the result page
		ret := e.do(http.MethodGet, "/v1/payments/vnpay/return?"+q.Encode(), "", nil)
		require.Equal(t, http.StatusFound, ret.Code, ret.Body.String())
		require.Equal(t, "/payment-result?orderId="+o.id, ret.Header().Get("Location"))
		require.Equal(t, "PAID", e.orderStatus(t, o.id))
		require.Equal(t, "RETURN_QUERY", e.str(t, `SELECT result_source FROM payment_attempt WHERE id = $1`, a.AttemptID))
		require.Equal(t, "NCB/ATM", e.str(t, `SELECT payer_fingerprint FROM payment_attempt WHERE id = $1`, a.AttemptID))
		// the IPN arrives after: already confirmed (02)
		ipn := e.do(http.MethodGet, "/v1/payments/vnpay/ipn?"+q.Encode(), "", nil)
		require.Equal(t, 200, ipn.Code)
		require.JSONEq(t, `{"RspCode":"02","Message":"Order already confirmed"}`, ipn.Body.String())
		// tampered → 97, logged
		bad := cloneValues(q)
		bad.Set("vnp_Amount", "100")
		ipn = e.do(http.MethodGet, "/v1/payments/vnpay/ipn?"+bad.Encode(), "", nil)
		require.JSONEq(t, `{"RspCode":"97","Message":"Invalid signature"}`, ipn.Body.String())
		require.Equal(t, 3, e.count(t, `SELECT count(*) FROM payment_callback_log WHERE provider = 'VNPAY' AND provider_ref = $1`, ar.ref))
		require.Equal(t, 1, e.count(t, `SELECT count(*) FROM payment_callback_log WHERE provider = 'VNPAY' AND provider_ref = $1
            AND channel = 'RETURN' AND outcome = 'APPLIED' AND signature_valid`, ar.ref))
		// unknown reference
		nf := url.Values{"vnp_Amount": {"100"}, "vnp_ResponseCode": {"00"}, "vnp_TmnCode": {"DTICKET1"},
			"vnp_TransactionStatus": {"00"}, "vnp_TxnRef": {"UNKNOWNREF"}}
		nf.Set("vnp_SecureHash", hmac512(vnpHashData(nf)))
		ipn = e.do(http.MethodGet, "/v1/payments/vnpay/ipn?"+nf.Encode(), "", nil)
		require.JSONEq(t, `{"RspCode":"01","Message":"Order not found"}`, ipn.Body.String())
		require.Equal(t, http.StatusNotFound, e.do(http.MethodGet, "/v1/payments/zalopay/ipn", "", nil).Code)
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
