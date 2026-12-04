package payments

import (
	"context"
	"errors"
	"net/url"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/dticket/backend/internal/platform/auditlog/auditlogtest"
)

type failingGateway struct{ *Mock }

func (failingGateway) CreatePayment(context.Context, Attempt) (string, error) {
	return "", errors.New("dial tcp: connection refused")
}
func (failingGateway) Query(context.Context, Attempt) (VerifiedResult, error) {
	return VerifiedResult{}, ErrBadSignature
}
func (failingGateway) Refund(context.Context, RefundReq) (RefundResult, error) {
	return RefundResult{}, &GatewayError{Provider: MethodVNPay, Op: "refund", Code: "99", Message: "Unexpected error"}
}

// Every outbound gateway call leaves one gateway record: provider, operation, references, result, duration,
// the order and the attempt; the answers are passed through untouched; no signature or URL token is recorded.
func TestGatewayCallsAreAudited(t *testing.T) {
	rec := auditlogtest.Capture(t, "commerce")
	mock := NewMock("dev-secret", "http://localhost:8080")
	a := Attempt{ID: "att-1", OrderID: "ord-1", OrderCode: "DT1", Provider: MethodMock, Method: "MOCK", ProviderRef: "DT1-1",
		ProviderRequestID: "rq-1", ProviderTxnID: "T1", Amount: 150000}
	ctx := context.Background()

	payURL, err := auditedCreate(ctx, mock, a)
	require.NoError(t, err)
	require.Equal(t, "http://localhost:8080/v1/payments/mock/pay?ref=DT1-1", payURL, "the caller gets the gateway's URL unchanged")

	mock.SetResult(VerifiedResult{ProviderRef: "DT1-1", ProviderTxnID: "T1", Outcome: OutcomeSuccess, ResultCode: "SUCCESS", Amount: 150000,
		Raw: map[string]string{"ref": "DT1-1", "sig": "MOCK-SIGNATURE", "vnp_CardNumber": "9704198526191432198",
			"payUrl": "https://pay.example/gw?t=OPAQUE-TOKEN&s=OPAQUE-SIG"}})
	res, err := auditedQuery(ctx, mock, a)
	require.NoError(t, err)
	require.Equal(t, OutcomeSuccess, res.Outcome)
	require.Equal(t, "MOCK-SIGNATURE", res.Raw["sig"], "the result the caller applies is not masked")

	rq := RefundReq{RefundID: "rf-1", RefundRef: "RF1", Attempt: a, Amount: 150000, Full: true, Reason: "LATE_PAYMENT"}
	rr, err := auditedRefund(ctx, "refund", mock.Refund, rq)
	require.NoError(t, err)
	require.Equal(t, RefundSucceeded, rr.Status)
	_, err = auditedRefund(ctx, "refund_query", mock.QueryRefund, rq)
	require.NoError(t, err)

	bad := failingGateway{mock}
	_, err = auditedCreate(ctx, bad, a)
	require.Error(t, err)
	_, err = auditedQuery(ctx, bad, a)
	require.ErrorIs(t, err, ErrBadSignature)
	_, err = auditedRefund(ctx, "refund", bad.Refund, rq)
	require.Error(t, err)

	got := rec.Wait(t, "gateway", 7)
	require.Len(t, got, 7)
	ops := []string{}
	for _, g := range got {
		ops = append(ops, g["operation"].(string)+":"+g["status"].(string))
		require.Equal(t, "MOCK", g["provider"])
		require.Equal(t, "DT1-1", g["providerRef"])
		require.Equal(t, "att-1", g["attemptId"])
		require.Equal(t, "ord-1", g["orderId"])
		require.Equal(t, "commerce", g["service"])
	}
	require.Equal(t, []string{"create:SUCCESS", "query:SUCCESS", "refund:SUCCEEDED", "refund_query:SUCCEEDED", "create:ERROR", "query:ERROR",
		"refund:ERROR"}, ops)
	require.Equal(t, map[string]any{"payUrl": "http://localhost:8080/v1/payments/mock/pay"}, got[0]["response"], "a URL without its query")
	require.Equal(t, map[string]any{"ref": "DT1-1", "requestId": "rq-1", "amount": "150000", "method": "MOCK", "orderCode": "DT1"}, got[0]["request"])
	require.NotContains(t, got[0], "signatureValid", "nothing was verified on a create")
	q := got[1]
	require.Equal(t, true, q["signatureValid"])
	require.Equal(t, "SUCCESS", q["resultCode"])
	require.Equal(t, "T1", q["providerTxnId"])
	require.Equal(t, map[string]any{"ref": "DT1-1", "payUrl": "https://pay.example/gw"}, q["response"])
	require.Equal(t, "MOCKRF-RF1", got[2]["response"].(map[string]any)["refundTxnId"])
	require.Equal(t, "RF1", got[2]["request"].(map[string]any)["refundRef"])
	require.Equal(t, false, got[5]["signatureValid"], "an answer whose signature did not verify")
	require.NotContains(t, got[4], "signatureValid")
	require.Equal(t, "99", got[6]["resultCode"])
	for _, r := range rec.Raw() {
		for _, s := range []string{"MOCK-SIGNATURE", "OPAQUE", "9704198526191432198"} {
			require.NotContains(t, string(r.Value), s)
		}
		require.Equal(t, "ord-1", string(r.Key))
	}
}

// A callback's record: what the gateway sent without its signature, whether it verified, the outcome.
func TestCallbackIsAudited(t *testing.T) {
	rec := auditlogtest.Capture(t, "commerce")
	mock := NewMock("dev-secret", "http://localhost:8080")
	q := mock.SignForm("DT1-1", OutcomeSuccess, 150000, "T1")
	res, err := mock.VerifyCallback(q)
	require.NoError(t, err)
	auditCallback(context.Background(), MethodMock, "ipn", q, res, true, "APPLIED", 200, time.Now().Add(-30*time.Millisecond))
	forged := url.Values{"ref": {"DT1-1"}, "outcome": {"SUCCESS"}, "amount": {"1"}, "txn": {"T9"}, "sig": {"FORGED-SIG"}}
	_, err = mock.VerifyCallback(forged)
	require.ErrorIs(t, err, ErrBadSignature)
	auditCallback(context.Background(), MethodMock, "ipn", forged, VerifiedResult{}, false, "REJECTED_SIGNATURE", 400, time.Now())
	got := rec.Wait(t, "gateway", 2)
	ok, bad := got[0], got[1]
	require.Equal(t, "ipn", ok["operation"])
	require.Equal(t, true, ok["signatureValid"])
	require.Equal(t, "APPLIED", ok["status"])
	require.Equal(t, "SUCCESS", ok["resultCode"])
	require.Equal(t, "T1", ok["providerTxnId"])
	require.GreaterOrEqual(t, ok["durationMs"], float64(30))
	require.Equal(t, map[string]any{"ref": "DT1-1", "outcome": "SUCCESS", "amount": "150000", "txn": "T1"}, ok["request"])
	require.Equal(t, map[string]any{"httpStatus": "200", "outcome": "SUCCESS"}, ok["response"])
	require.Equal(t, false, bad["signatureValid"])
	require.Equal(t, "REJECTED_SIGNATURE", bad["status"])
	require.Equal(t, "DT1-1", bad["providerRef"], "the reference claimed, for the trace")
	for _, r := range rec.Raw() {
		require.NotContains(t, string(r.Value), "FORGED-SIG")
		require.NotContains(t, string(r.Value), q.Get("sig"))
	}
}
