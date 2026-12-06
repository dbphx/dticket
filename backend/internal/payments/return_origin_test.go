package payments

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"net/url"
	"testing"

	"github.com/stretchr/testify/require"
)

// The browser comes back from the gateway to the origin the buyer started on, when it is allowed
// (PAYMENT_RETURN_ORIGINS); anything else, or nothing, falls back to the public base (GO-API-139).
func TestReturnOriginAllowList(t *testing.T) {
	m := (&Module{}).WithReturnOrigins([]string{"http://localhost:8080", "HTTP://127.0.0.1:8080/", "https://dticket-dev.dcompa.online"})
	req := func(h map[string]string) *http.Request {
		r := httptest.NewRequest(http.MethodPost, "/v1/me/orders/x/payments", nil)
		for k, v := range h {
			r.Header.Set(k, v)
		}
		return r
	}
	for _, c := range []struct {
		name string
		h    map[string]string
		want string
	}{
		{"allowed origin", map[string]string{"Origin": "http://localhost:8080"}, "http://localhost:8080"},
		{"allowed, other case", map[string]string{"Origin": "HTTP://LOCALHOST:8080"}, "http://localhost:8080"},
		{"normalized list entry", map[string]string{"Origin": "http://127.0.0.1:8080"}, "http://127.0.0.1:8080"},
		{"tunnel origin", map[string]string{"Origin": "https://dticket-dev.dcompa.online"}, "https://dticket-dev.dcompa.online"},
		{"referer fallback", map[string]string{"Referer": "http://localhost:8080/checkout?orderId=1"}, "http://localhost:8080"},
		{"null origin, referer fallback", map[string]string{"Origin": "null", "Referer": "http://localhost:8080/checkout"}, "http://localhost:8080"},
		{"origin wins over referer", map[string]string{"Origin": "https://evil.example", "Referer": "http://localhost:8080/"}, ""},
		{"missing", nil, ""},
		{"null", map[string]string{"Origin": "null"}, ""},
		{"not listed", map[string]string{"Origin": "https://evil.example"}, ""},
		{"different port", map[string]string{"Origin": "http://localhost:8081"}, ""},
		{"different scheme", map[string]string{"Origin": "https://localhost:8080"}, ""},
		{"path", map[string]string{"Origin": "http://localhost:8080/x"}, ""},
		{"userinfo", map[string]string{"Origin": "http://u@localhost:8080"}, ""},
		{"userinfo referer", map[string]string{"Referer": "http://u:p@localhost:8080/checkout"}, ""},
		{"suffix trick", map[string]string{"Origin": "http://localhost:8080.evil.example"}, ""},
		{"malformed referer", map[string]string{"Referer": "::not a url"}, ""},
	} {
		require.Equal(t, c.want, m.returnOrigin(req(c.h)), c.name)
	}
	// no list: always the public base
	require.Equal(t, "", (&Module{}).returnOrigin(req(map[string]string{"Origin": "http://localhost:8080"})))
}

// VNPay signs vnp_ReturnUrl: the chosen origin is in the signed parameters; the public base otherwise.
func TestVNPayReturnURLFollowsReturnBase(t *testing.T) {
	v := testVNPay("")
	a := testAttempt()
	a.ReturnBase = "http://localhost:8080"
	payURL, err := v.CreatePayment(context.Background(), a)
	require.NoError(t, err)
	u, err := url.Parse(payURL)
	require.NoError(t, err)
	q := u.Query()
	require.Equal(t, "http://localhost:8080/v1/payments/vnpay/return", q.Get("vnp_ReturnUrl"))
	require.Equal(t, hmac512(vnpHashData(q)), q.Get("vnp_SecureHash"))
	require.Contains(t, u.RawQuery, "vnp_ReturnUrl=http%3A%2F%2Flocalhost%3A8080%2Fv1%2Fpayments%2Fvnpay%2Freturn&")

	a.ReturnBase = ""
	payURL, err = v.CreatePayment(context.Background(), a)
	require.NoError(t, err)
	u, _ = url.Parse(payURL)
	require.Equal(t, "https://shop.example/v1/payments/vnpay/return", u.Query().Get("vnp_ReturnUrl"))
}

// MoMo: redirectUrl follows the chosen origin (signed), ipnUrl stays on the public base.
func TestMoMoRedirectFollowsReturnBaseIPNDoesNot(t *testing.T) {
	var got map[string]any
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		require.NoError(t, json.NewDecoder(r.Body).Decode(&got))
		_ = json.NewEncoder(w).Encode(map[string]any{"resultCode": 0, "payUrl": "https://test-payment.momo.vn/pay"})
	}))
	defer srv.Close()
	m := testMoMo(srv.URL)
	a := momoAttempt()
	a.ReturnBase = "http://localhost:8080"
	_, err := m.CreatePayment(context.Background(), a)
	require.NoError(t, err)
	require.Equal(t, "http://localhost:8080/v1/payments/momo/return", got["redirectUrl"])
	require.Equal(t, "https://shop.example/v1/payments/momo/ipn", got["ipnUrl"])
	f := map[string]string{"amount": "1500000"} // a JSON number in the body
	for _, k := range []string{"extraData", "ipnUrl", "orderId", "orderInfo", "partnerCode", "redirectUrl", "requestId", "requestType"} {
		f[k], _ = got[k].(string)
	}
	require.Equal(t, m.sign(f), got["signature"])
}

// The mock pay page is a browser page on our side: it follows the chosen origin too.
func TestMockPayURLFollowsReturnBase(t *testing.T) {
	m := NewMock("mock-secret", "https://shop.example")
	u, err := m.CreatePayment(context.Background(), Attempt{ProviderRef: "REF", ReturnBase: "http://localhost:8080"})
	require.NoError(t, err)
	require.Equal(t, "http://localhost:8080/v1/payments/mock/pay?ref=REF", u)
}
