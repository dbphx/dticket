package pii

import (
	"encoding/json"
	"testing"

	"github.com/stretchr/testify/require"
)

func TestEmail(t *testing.T) {
	for in, want := range map[string]string{
		"an.nguyen@example.com": "a***@example.com", "A@b.vn": "A***@b.vn", "": "", "  ": "",
		"not-an-email": "***", "@x.vn": "***", "x@": "***", "đức@example.vn": "đ***@example.vn",
	} {
		require.Equal(t, want, Email(in), in)
	}
}

func TestPhone(t *testing.T) {
	for in, want := range map[string]string{
		"+84912345678": "***678", "0912 345 678": "***678", "": "", "12": "***", "123": "***", "1234": "***234",
	} {
		require.Equal(t, want, Phone(in), in)
	}
}

func TestDenied(t *testing.T) {
	for _, k := range []string{"token", "accessToken", "refresh_token", "client_secret", "vnp_SecureHash", "signature", "X-Signature",
		"password", "passwordHash", "otp", "otpCode", "card", "card_number", "cardNumber", "cvv", "Authorization", "Set-Cookie", "api_key"} {
		require.True(t, Denied(k), k)
	}
	for _, k := range []string{"orderId", "customer_id", "ip", "admissionJti", "deviceHash", "buyerEmail", "phone", "total", "idempotencyKey"} {
		require.False(t, Denied(k), k)
	}
}

func TestMaskRecursive(t *testing.T) {
	in := `{
	  "orderId": "o-1", "ip": "203.0.113.9", "buyerEmail": "an@example.com", "buyer_email": "binh@example.com",
	  "phone": "+84912345678", "phoneVerified": true, "fullName": "Nguyễn An", "accessToken": "eyJ…",
	  "note": "gửi tới chi@example.com rồi", "contact": "dung@example.com",
	  "snapshot": {"buyerEmail": "an@example.com", "card": {"number": "4111"}, "items": [{"otp": "123456", "seatLabel": "A-1", "email": "e@x.vn"}]},
	  "emails": ["a1@x.vn", "b2@x.vn"], "n": 5, "nil": null
	}`
	var v any
	require.NoError(t, json.Unmarshal([]byte(in), &v))
	out := Mask(v).(map[string]any)
	require.Equal(t, "o-1", out["orderId"])
	require.Equal(t, "203.0.113.9", out["ip"])
	require.Equal(t, "a***@example.com", out["buyerEmail"])
	require.Equal(t, "b***@example.com", out["buyer_email"])
	require.Equal(t, "***678", out["phone"])
	require.Equal(t, true, out["phoneVerified"])
	require.Equal(t, "Nguyễn An", out["fullName"])
	require.NotContains(t, out, "accessToken")
	require.Equal(t, "gửi tới c***@example.com rồi", out["note"])
	require.Equal(t, "d***@example.com", out["contact"])
	snap := out["snapshot"].(map[string]any)
	require.Equal(t, "a***@example.com", snap["buyerEmail"])
	require.NotContains(t, snap, "card")
	item := snap["items"].([]any)[0].(map[string]any)
	require.NotContains(t, item, "otp")
	require.Equal(t, "A-1", item["seatLabel"])
	require.Equal(t, "e***@x.vn", item["email"])
	require.Equal(t, []any{"a***@x.vn", "b***@x.vn"}, out["emails"])
	require.Contains(t, out, "nil")
	// the input is not changed
	require.Equal(t, "an@example.com", v.(map[string]any)["buyerEmail"])
	require.Contains(t, v.(map[string]any), "accessToken")
}

func TestText(t *testing.T) {
	require.Equal(t, "550 mailbox a***@example.com unknown", Text("550 mailbox an@example.com unknown"))
	require.Equal(t, "no address here", Text("no address here"))
}
