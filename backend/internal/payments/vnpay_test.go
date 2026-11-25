package payments

import (
	"context"
	"crypto/hmac"
	"crypto/sha512"
	"encoding/hex"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
)

const vnpSecret = "VNPTESTSECRET0123456789ABCDEFGHIJ"

// hmac512 is the documented VNPay signature: hex HMAC-SHA512 of the data with the hash secret.
func hmac512(data string) string {
	m := hmac.New(sha512.New, []byte(vnpSecret))
	m.Write([]byte(data))
	return hex.EncodeToString(m.Sum(nil))
}

func testVNPay(apiURL string) *VNPay {
	return NewVNPay(VNPayConfig{TmnCode: "DTICKET1", HashSecret: vnpSecret,
		PayURL: "https://sandbox.vnpayment.vn/paymentv2/vpcpay.html", APIURL: apiURL,
		PublicBaseURL: "https://shop.example"})
}

func testAttempt() Attempt {
	return Attempt{ID: "8c2b6a3e-2d6c-5a8e-9f1d-0123456789ab", OrderID: "o-1", OrderCode: "DT261125ABCDEF", Seq: 1,
		Provider: MethodVNPay, Method: "VNPAY", ProviderRef: "ABCDEFGHIJKLMNOPQRST", Amount: 1_500_000,
		ProviderCreatedAt: time.Date(2026, 11, 25, 3, 30, 0, 0, time.UTC), // 10:30:00 in Asia/Ho_Chi_Minh
		ExpiresAt:         time.Date(2026, 11, 25, 3, 40, 0, 0, time.UTC),
		ClientIP:          "203.0.113.7"}
}

func TestVNPaySignRoundTrip(t *testing.T) {
	v := testVNPay("")
	payURL, err := v.CreatePayment(context.Background(), testAttempt())
	require.NoError(t, err)
	// the documented algorithm by hand: vnp_* sorted by name, values URL-encoded with '+' for spaces
	data := "vnp_Amount=150000000&vnp_Command=pay&vnp_CreateDate=20261125103000&vnp_CurrCode=VND" +
		"&vnp_ExpireDate=20261125104000&vnp_IpAddr=203.0.113.7&vnp_Locale=vn" +
		"&vnp_OrderInfo=Thanh+toan+don+DT261125ABCDEF&vnp_OrderType=other" +
		"&vnp_ReturnUrl=https%3A%2F%2Fshop.example%2Fv1%2Fpayments%2Fvnpay%2Freturn" +
		"&vnp_TmnCode=DTICKET1&vnp_TxnRef=ABCDEFGHIJKLMNOPQRST&vnp_Version=2.1.0"
	require.Equal(t, "https://sandbox.vnpayment.vn/paymentv2/vpcpay.html?"+data+"&vnp_SecureHash="+hmac512(data), payURL)

	// IPN: the gateway's parameters, signed the same way
	ipnData := "vnp_Amount=150000000&vnp_BankCode=NCB&vnp_BankTranNo=VNP14226112&vnp_CardType=ATM" +
		"&vnp_OrderInfo=Thanh+toan+don+DT261125ABCDEF&vnp_PayDate=20261125103500&vnp_ResponseCode=00" +
		"&vnp_TmnCode=DTICKET1&vnp_TransactionNo=14226112&vnp_TransactionStatus=00&vnp_TxnRef=ABCDEFGHIJKLMNOPQRST"
	q, err := url.ParseQuery(ipnData)
	require.NoError(t, err)
	q.Set("vnp_SecureHashType", "HmacSHA512") // excluded from the hash
	q.Set("vnp_SecureHash", strings.ToUpper(hmac512(ipnData)))
	r, err := v.VerifyCallback(q)
	require.NoError(t, err)
	require.Equal(t, MethodVNPay, r.Provider)
	require.Equal(t, "ABCDEFGHIJKLMNOPQRST", r.ProviderRef)
	require.Equal(t, "14226112", r.ProviderTxnID)
	require.Equal(t, OutcomeSuccess, r.Outcome)
	require.Equal(t, int64(1_500_000), r.Amount)
	require.Equal(t, "00", r.ResultCode)
	require.Equal(t, "NCB/ATM", r.PayerFingerprint)

	// a masked card number in the signed parameters makes the fingerprint payer-specific (risk PAYMENT_FANOUT)
	cardData := "vnp_Amount=150000000&vnp_BankCode=NCB&vnp_CardNumber=970419xxxxxx0001&vnp_CardType=ATM" +
		"&vnp_ResponseCode=00&vnp_TmnCode=DTICKET1&vnp_TransactionNo=14226112&vnp_TransactionStatus=00&vnp_TxnRef=ABCDEFGHIJKLMNOPQRST"
	cq, err := url.ParseQuery(cardData)
	require.NoError(t, err)
	cq.Set("vnp_SecureHash", hmac512(cardData))
	cr, err := v.VerifyCallback(cq)
	require.NoError(t, err)
	require.Equal(t, "NCB/ATM/970419xxxxxx0001", cr.PayerFingerprint)
	// a full card number is never stored as sent
	panData := "vnp_Amount=150000000&vnp_BankCode=NCB&vnp_CardNumber=9704198526191432198&vnp_CardType=ATM" +
		"&vnp_ResponseCode=00&vnp_TmnCode=DTICKET1&vnp_TransactionNo=14226112&vnp_TransactionStatus=00&vnp_TxnRef=ABCDEFGHIJKLMNOPQRST"
	pq, err := url.ParseQuery(panData)
	require.NoError(t, err)
	pq.Set("vnp_SecureHash", hmac512(panData))
	pr, err := v.VerifyCallback(pq)
	require.NoError(t, err)
	require.Equal(t, "NCB/ATM/970419xxxxxxxxx2198", pr.PayerFingerprint)

	// tamper one parameter → ErrBadSignature
	bad := cloneValues(q)
	bad.Set("vnp_Amount", "100")
	_, err = v.VerifyCallback(bad)
	require.ErrorIs(t, err, ErrBadSignature)
	// missing hash
	bad = cloneValues(q)
	bad.Del("vnp_SecureHash")
	_, err = v.VerifyCallback(bad)
	require.ErrorIs(t, err, ErrBadSignature)
	// valid signature for another merchant → refused like a bad signature (05 §6.6 merchant check)
	other := strings.Replace(ipnData, "DTICKET1", "OTHERTMN", 1)
	q2, _ := url.ParseQuery(other)
	q2.Set("vnp_SecureHash", hmac512(other))
	_, err = v.VerifyCallback(q2)
	require.ErrorIs(t, err, ErrBadSignature)

	// customer cancelled on the gateway page (24) → FAILED
	cancelled := strings.Replace(strings.Replace(ipnData, "vnp_ResponseCode=00", "vnp_ResponseCode=24", 1),
		"vnp_TransactionStatus=00", "vnp_TransactionStatus=02", 1)
	q3, _ := url.ParseQuery(cancelled)
	q3.Set("vnp_SecureHash", hmac512(cancelled))
	r, err = v.VerifyCallback(q3)
	require.NoError(t, err)
	require.Equal(t, OutcomeFailed, r.Outcome)
	require.Equal(t, "24", r.ResultCode)
}

func cloneValues(q url.Values) url.Values {
	out := url.Values{}
	for k, v := range q {
		out[k] = append([]string(nil), v...)
	}
	return out
}

func TestVNPayIPNResponses(t *testing.T) {
	v := testVNPay("")
	cases := []struct {
		out  ApplyOutcome
		err  error
		code string
	}{
		{Applied, nil, "00"}, {Late, nil, "00"}, {Refunded, nil, "00"}, {Failed, nil, "00"},
		{Duplicate, nil, "02"}, {NotFound, nil, "01"}, {AmountMismatch, nil, "04"},
		{"", ErrBadSignature, "97"}, {"", errors.New("db down"), "99"},
	}
	for _, c := range cases {
		status, body := v.IPNResponse(c.out, c.err)
		require.Equal(t, http.StatusOK, status)
		var b struct{ RspCode, Message string }
		require.NoError(t, json.Unmarshal(body, &b), string(body))
		require.Equal(t, c.code, b.RspCode, "%s %v", c.out, c.err)
		require.NotEmpty(t, b.Message)
	}
}

// TestVNPayQueryAndRefund drives querydr / refund against a fake merchant API: the request hash is the
// documented '|'-joined field list, the response hash is verified.
func TestVNPayQueryAndRefund(t *testing.T) {
	var lastCmd string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var req map[string]string
		require.NoError(t, json.NewDecoder(r.Body).Decode(&req))
		lastCmd = req["vnp_Command"]
		var want string
		switch lastCmd {
		case "querydr":
			want = strings.Join([]string{req["vnp_RequestId"], "2.1.0", "querydr", "DTICKET1", "ABCDEFGHIJKLMNOPQRST",
				"20261125103000", req["vnp_CreateDate"], "203.0.113.7", req["vnp_OrderInfo"]}, "|")
		case "refund":
			want = strings.Join([]string{req["vnp_RequestId"], "2.1.0", "refund", "DTICKET1", "02", "ABCDEFGHIJKLMNOPQRST",
				"150000000", "14226112", "20261125103000", "system", req["vnp_CreateDate"], req["vnp_IpAddr"], req["vnp_OrderInfo"]}, "|")
		}
		if hmac512(want) != req["vnp_SecureHash"] {
			w.WriteHeader(400)
			return
		}
		resp := map[string]string{"vnp_ResponseId": "R1", "vnp_Command": lastCmd, "vnp_ResponseCode": "00",
			"vnp_Message": "OK", "vnp_TmnCode": "DTICKET1", "vnp_TxnRef": "ABCDEFGHIJKLMNOPQRST", "vnp_Amount": "150000000",
			"vnp_BankCode": "NCB", "vnp_PayDate": "20261125103500", "vnp_TransactionNo": "14226112",
			"vnp_TransactionType": "01", "vnp_TransactionStatus": "00", "vnp_OrderInfo": req["vnp_OrderInfo"],
			"vnp_PromotionCode": "", "vnp_PromotionAmount": "", "vnp_CardNumber": "9704198526191432"}
		var fields []string
		if lastCmd == "querydr" {
			fields = vnpQueryResponseFields
		} else {
			resp["vnp_TransactionType"] = "02"
			fields = vnpRefundResponseFields
		}
		parts := make([]string, len(fields))
		for i, f := range fields {
			parts[i] = resp[f]
		}
		resp["vnp_SecureHash"] = hmac512(strings.Join(parts, "|"))
		_ = json.NewEncoder(w).Encode(resp)
	}))
	defer srv.Close()
	v := testVNPay(srv.URL)
	a := testAttempt()
	r, err := v.Query(context.Background(), a)
	require.NoError(t, err)
	require.Equal(t, "querydr", lastCmd)
	require.Equal(t, OutcomeSuccess, r.Outcome)
	require.Equal(t, int64(1_500_000), r.Amount)
	require.Equal(t, "14226112", r.ProviderTxnID)
	require.Equal(t, "970419xxxxxx1432", r.Raw["vnp_CardNumber"], "a PAN never reaches Raw")

	a.ProviderTxnID = "14226112"
	rr, err := v.Refund(context.Background(), RefundReq{RefundID: "0190f2c4-0000-7000-8000-000000000001",
		RefundRef: "0190f2c4000070008000000000000001", Attempt: a, Amount: 1_500_000, Full: true, Reason: "LATE_PAYMENT"})
	require.NoError(t, err)
	require.Equal(t, "refund", lastCmd)
	require.Equal(t, RefundSucceeded, rr.Status)
	require.Equal(t, "970419xxxxxx1432", rr.Raw["vnp_CardNumber"])
}
