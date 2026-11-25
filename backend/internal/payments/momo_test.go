package payments

import (
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"net/url"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
)

const (
	momoSecret    = "MOMOTESTSECRETKEY0123456789abcdef"
	momoAccessKey = "MOMOACCESSKEY01"
	momoPartner   = "MOMOTEST0001"
)

// hmac256 is the documented MoMo signature: hex HMAC-SHA256 of the raw string with the secret key.
func hmac256(raw string) string {
	m := hmac.New(sha256.New, []byte(momoSecret))
	m.Write([]byte(raw))
	return hex.EncodeToString(m.Sum(nil))
}

func testMoMo(endpoint string) *MoMo {
	return NewMoMo(MoMoConfig{PartnerCode: momoPartner, AccessKey: momoAccessKey, SecretKey: momoSecret,
		Endpoint: endpoint, PublicBaseURL: "https://shop.example"})
}

func momoAttempt() Attempt {
	a := testAttempt()
	a.Provider, a.Method = MethodMoMo, "MOMO"
	a.ProviderRequestID = a.ID
	return a
}

func TestMoMoSignRoundTrip(t *testing.T) {
	a := momoAttempt()
	extra := base64.StdEncoding.EncodeToString([]byte(`{"attemptId":"` + a.ID + `"}`))
	var got map[string]any
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		require.Equal(t, "/v2/gateway/api/create", r.URL.Path)
		dec := json.NewDecoder(r.Body)
		dec.UseNumber()
		require.NoError(t, dec.Decode(&got))
		_ = json.NewEncoder(w).Encode(map[string]any{"partnerCode": momoPartner, "requestId": a.ID, "orderId": a.ProviderRef,
			"amount": 1500000, "resultCode": 0, "message": "Thành công.", "payUrl": "https://test-payment.momo.vn/v2/gateway/pay?t=abc"})
	}))
	defer srv.Close()
	m := testMoMo(srv.URL)
	m.now = func() time.Time { return time.Date(2026, 11, 25, 3, 31, 0, 0, time.UTC) } // 9 min before expiry
	payURL, err := m.CreatePayment(context.Background(), a)
	require.NoError(t, err)
	require.Equal(t, "https://test-payment.momo.vn/v2/gateway/pay?t=abc", payURL)
	// the documented raw string by hand: keys a→z, values not URL-encoded
	raw := "accessKey=" + momoAccessKey + "&amount=1500000&extraData=" + extra +
		"&ipnUrl=https://shop.example/v1/payments/momo/ipn&orderId=ABCDEFGHIJKLMNOPQRST" +
		"&orderInfo=Thanh toan don DT261125ABCDEF&partnerCode=" + momoPartner +
		"&redirectUrl=https://shop.example/v1/payments/momo/return&requestId=" + a.ID + "&requestType=captureWallet"
	require.Equal(t, hmac256(raw), got["signature"])
	require.Equal(t, json.Number("1500000"), got["amount"])
	require.Equal(t, a.ProviderRef, got["orderId"])
	require.Equal(t, a.ID, got["requestId"])
	require.Equal(t, json.Number("9"), got["orderExpireTime"])

	// IPN
	ipn := url.Values{"partnerCode": {momoPartner}, "orderId": {a.ProviderRef}, "requestId": {a.ID}, "amount": {"1500000"},
		"orderInfo": {"Thanh toan don DT261125ABCDEF"}, "orderType": {"momo_wallet"}, "transId": {"4088878653"},
		"resultCode": {"0"}, "message": {"Successful."}, "payType": {"qr"}, "responseTime": {"1764041700000"},
		"extraData": {extra}}
	ipnRaw := "accessKey=" + momoAccessKey + "&amount=1500000&extraData=" + extra + "&message=Successful." +
		"&orderId=ABCDEFGHIJKLMNOPQRST&orderInfo=Thanh toan don DT261125ABCDEF&orderType=momo_wallet" +
		"&partnerCode=" + momoPartner + "&payType=qr&requestId=" + a.ID + "&responseTime=1764041700000&resultCode=0&transId=4088878653"
	ipn.Set("signature", hmac256(ipnRaw))
	r, err := m.VerifyCallback(ipn)
	require.NoError(t, err)
	require.Equal(t, MethodMoMo, r.Provider)
	require.Equal(t, a.ProviderRef, r.ProviderRef)
	require.Equal(t, "4088878653", r.ProviderTxnID)
	require.Equal(t, OutcomeSuccess, r.Outcome)
	require.Equal(t, int64(1_500_000), r.Amount)
	require.Equal(t, "momo/qr", r.PayerFingerprint)

	bad := cloneValues(ipn)
	bad.Set("amount", "1000")
	_, err = m.VerifyCallback(bad)
	require.ErrorIs(t, err, ErrBadSignature)
	bad = cloneValues(ipn)
	bad.Set("signature", "00")
	_, err = m.VerifyCallback(bad)
	require.ErrorIs(t, err, ErrBadSignature)

	// pending / failed result codes
	for code, want := range map[string]Outcome{"1000": OutcomePending, "9000": OutcomePending, "1006": OutcomeFailed} {
		q := cloneValues(ipn)
		q.Set("resultCode", code)
		q.Set("signature", hmac256("accessKey="+momoAccessKey+"&amount=1500000&extraData="+extra+"&message=Successful."+
			"&orderId=ABCDEFGHIJKLMNOPQRST&orderInfo=Thanh toan don DT261125ABCDEF&orderType=momo_wallet"+
			"&partnerCode="+momoPartner+"&payType=qr&requestId="+a.ID+"&responseTime=1764041700000&resultCode="+code+"&transId=4088878653"))
		r, err := m.VerifyCallback(q)
		require.NoError(t, err)
		require.Equal(t, want, r.Outcome, code)
	}
}

func TestMoMoIPNResponses(t *testing.T) {
	m := testMoMo("")
	for _, out := range []ApplyOutcome{Applied, Late, Refunded, Failed, Duplicate, NotFound, AmountMismatch} {
		status, body := m.IPNResponse(out, nil)
		require.Equal(t, http.StatusNoContent, status, out)
		require.Empty(t, body)
	}
	status, _ := m.IPNResponse("", ErrBadSignature)
	require.Equal(t, http.StatusBadRequest, status)
	status, _ = m.IPNResponse("", errors.New("db down"))
	require.Equal(t, http.StatusInternalServerError, status)
}

func TestMoMoQueryAndRefund(t *testing.T) {
	a := momoAttempt()
	a.ProviderTxnID = "4088878653"
	refundRef := "0190f2c4000070008000000000000001"
	forge := false
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var req map[string]any
		dec := json.NewDecoder(r.Body)
		dec.UseNumber()
		require.NoError(t, dec.Decode(&req))
		s := func(k string) string { return toString(req[k]) }
		switch r.URL.Path {
		case "/v2/gateway/api/query":
			require.Equal(t, hmac256("accessKey="+momoAccessKey+"&orderId="+s("orderId")+"&partnerCode="+momoPartner+
				"&requestId="+s("requestId")), s("signature"))
			// response signature: accessKey + every scalar field but signature, a→z (refundTrans is not signed)
			sig := hmac256("accessKey=" + momoAccessKey + "&amount=1500000&message=Thành công.&orderId=" + a.ProviderRef +
				"&partnerCode=" + momoPartner + "&payType=qr&requestId=" + s("requestId") + "&resultCode=0&transId=4088878653")
			if forge {
				sig = hmac256("forged")
			}
			_ = json.NewEncoder(w).Encode(map[string]any{"partnerCode": momoPartner, "orderId": a.ProviderRef,
				"requestId": s("requestId"), "amount": 1500000, "transId": 4088878653, "resultCode": 0, "payType": "qr",
				"message": "Thành công.", "signature": sig,
				"refundTrans": []map[string]any{{"orderId": refundRef, "amount": 1500000, "resultCode": 0, "transId": 4088879999}}})
		case "/v2/gateway/api/refund":
			require.Equal(t, hmac256("accessKey="+momoAccessKey+"&amount=1500000&description="+s("description")+
				"&orderId="+refundRef+"&partnerCode="+momoPartner+"&requestId="+s("requestId")+"&transId=4088878653"), s("signature"))
			_ = json.NewEncoder(w).Encode(map[string]any{"orderId": refundRef, "requestId": s("requestId"), "amount": 1500000,
				"transId": 4088879999, "resultCode": 0, "message": "Thành công.",
				"signature": hmac256("accessKey=" + momoAccessKey + "&amount=1500000&message=Thành công.&orderId=" + refundRef +
					"&requestId=" + s("requestId") + "&resultCode=0&transId=4088879999")})
		default:
			w.WriteHeader(404)
		}
	}))
	defer srv.Close()
	m := testMoMo(srv.URL)
	r, err := m.Query(context.Background(), a)
	require.NoError(t, err)
	require.Equal(t, OutcomeSuccess, r.Outcome)
	require.Equal(t, int64(1_500_000), r.Amount)
	require.Equal(t, "4088878653", r.ProviderTxnID)

	req := RefundReq{RefundID: "0190f2c4-0000-7000-8000-000000000001", RefundRef: refundRef, Attempt: a, Amount: 1_500_000, Full: true, Reason: "LATE_PAYMENT"}
	rr, err := m.Refund(context.Background(), req)
	require.NoError(t, err)
	require.Equal(t, RefundSucceeded, rr.Status)
	require.Equal(t, "4088879999", rr.ProviderRefundTxnID)
	qr, err := m.QueryRefund(context.Background(), req)
	require.NoError(t, err)
	require.Equal(t, RefundSucceeded, qr.Status)
	req.RefundRef = "unknown"
	qr, err = m.QueryRefund(context.Background(), req)
	require.NoError(t, err)
	require.Equal(t, RefundNotFound, qr.Status)

	// a response whose signature does not verify is not trusted
	forge = true
	_, err = m.Query(context.Background(), a)
	require.ErrorIs(t, err, ErrBadSignature)
	_, err = m.QueryRefund(context.Background(), req)
	require.ErrorIs(t, err, ErrBadSignature)
}

func TestMockSignRoundTrip(t *testing.T) {
	m := NewMock("mock-secret", "https://shop.example")
	f := m.SignForm("ABCDEFGHIJKLMNOPQRST", OutcomeSuccess, 1_500_000, "MOCK-1")
	r, err := m.VerifyCallback(f)
	require.NoError(t, err)
	require.Equal(t, OutcomeSuccess, r.Outcome)
	require.Equal(t, int64(1_500_000), r.Amount)
	require.Equal(t, "MOCK-1", r.ProviderTxnID)
	f.Set("amount", "1")
	_, err = m.VerifyCallback(f)
	require.ErrorIs(t, err, ErrBadSignature)
	u, err := m.CreatePayment(context.Background(), Attempt{ProviderRef: "ABCDEFGHIJKLMNOPQRST"})
	require.NoError(t, err)
	require.Equal(t, "https://shop.example/v1/payments/mock/pay?ref=ABCDEFGHIJKLMNOPQRST", u)
}
