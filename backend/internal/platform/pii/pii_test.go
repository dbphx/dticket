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

func TestInitialsAndTail(t *testing.T) {
	for in, want := range map[string]string{
		"Nguyen Van A": "N. V. A.", "Nguyễn Thị Ánh": "N. T. Á.", "  đức  ": "Đ.", "": "", "   ": "", "123 456": "***", "An": "A.",
	} {
		require.Equal(t, want, Initials(in), in)
	}
	tail := Tail(3)
	require.Equal(t, "*******2WT", tail("DY31QSN2WT"))
	require.Equal(t, "***", tail("ABC"))
	require.Equal(t, "", tail(""))
	require.Equal(t, "**ếng", Tail(3)("tiếng"))
}

func TestWords(t *testing.T) {
	for in, want := range map[string][]string{
		"vnp_SecureHash": {"vnp", "secure", "hash"}, "X-Signature": {"x", "signature"}, "notPaid": {"not", "paid"},
		"paymentURL": {"payment", "url"}, "URLPath": {"url", "path"}, "otp": {"otp"}, "card_number": {"card", "number"},
		"buyerName": {"buyer", "name"}, "address2Line": {"address", "2", "line"}, "": nil, "__": nil,
	} {
		require.Equal(t, want, Words(in), in)
	}
}

func TestDenied(t *testing.T) {
	for _, k := range []string{"token", "accessToken", "refresh_token", "client_secret", "vnp_SecureHash", "signature", "X-Signature",
		"password", "passwordHash", "otp", "otpCode", "OTP", "card", "card_number", "cardNumber", "cvv", "Authorization", "Set-Cookie",
		"api_key", "apiKey", "apikey", "privateKey", "SECRET_KEY", "pin", "pinCode", "credentials",
		// one lower-case word, no boundary to split on
		"passwordhash", "refreshtoken", "accesstoken", "clientsecret", "creditcard", "securehash", "cardnumber", "PASSWORDHASH"} {
		require.True(t, Denied(k), k)
	}
	// short words are whole words only
	for _, k := range []string{"notPaid", "discard", "discarded", "hotpath", "scorecard", "keyboard", "shipping", "pinned", "opinion", "spinner"} {
		require.False(t, Denied(k), k)
	}
	// accepted false positives of the substring match: more is dropped, nothing leaks
	for _, k := range []string{"tokenizer", "secretary"} {
		require.True(t, Denied(k), k)
	}
}

// Every key of every event message (backend/gen/dticket/events/v1, protojson names and proto names) and the
// keys phase 2 will send must survive: an id or a lookup key dropped by the deny-list would break the trace.
func TestDeniedKeepsTheEventKeys(t *testing.T) {
	for _, k := range []string{"orderId", "order_id", "orderCode", "customerId", "showId", "eventId", "channel", "total", "admissionJti", "admission_jti",
		"holdExpiresAt", "paidAttemptId", "late", "snapshot", "buyerEmail", "buyerName", "items", "paidAt", "eventTitle", "showName", "showStartsAt",
		"venueName", "venueAddress", "orderItemId", "ticketTypeId", "ticketTypeName", "showSeatId", "seatLabel", "unitPrice", "zoneCode",
		"ticketTypeNo", "reason", "refundId", "amount", "refundedAmount", "attemptId", "orderItemIds", "refundKind", "kind", "voidReason",
		"completedAt", "permanent", "resultCode", "incidentId", "type", "ticketIds", "tickets", "ticketId", "code", "gateId", "scannedAt",
		"scanId", "deviceId", "scanIds", "gateIds", "emailId", "status", "error", "version", "slug", "title", "saleStoppedAt", "shows",
		"holdTtlSeconds", "maxPerCustomerPerShow", "isListed", "venueId", "startsAt", "endsAt", "maxPerCustomer", "seatmapViewBox", "ticketTypes",
		"name", "seqNo", "description", "price", "mode", "saleStartsAt", "saleEndsAt", "sortOrder", "minPerOrder", "maxPerOrder",
		"initialCapacity", "inventoryBuckets", "asOf", "seatsAvailable", "capacity", "available", "phoneVerified", "fullName", "email", "phone",
		"queueId", "epoch", "sessionId", "state", "requirePhoneVerified", "turnstileMode", "opensAt", "closesAt", "prequeueAt", "holdBudget",
		"holdRate", "jti", "revokedAt", "expiresAt",
		// phase 2 (audit records)
		"requestId", "ip", "deviceHash", "idempotencyKeyHash", "idempotencyKey", "provider", "providerRef", "providerTxnId", "durationMs",
		"userAgent", "route", "method", "instance", "service"} {
		require.False(t, Denied(k), k)
	}
}

func TestMaskRecursive(t *testing.T) {
	in := `{
	  "orderId": "o-1", "ip": "203.0.113.9", "buyerEmail": "an@example.com", "buyer_email": "binh@example.com",
	  "phone": "+84912345678", "phoneVerified": true, "fullName": "Nguyễn Văn An", "buyer_name": "Tran Thi B", "accessToken": "eyJ…",
	  "eventTitle": "Indie Night: Mây Lang Thang", "showName": "Suất tối", "venueName": "Nhà hát Lớn", "ticketTypeName": "Vé thường",
	  "note": "gửi tới chi@example.com rồi", "contact": "dung@example.com", "notPaid": "kept",
	  "reason": "khách gọi 0912345678 báo lỗi, đơn 01a23575-cc80-7e37-ac86-0912345678ab",
	  "customerId": "01a23575-cc80-7e37-ac86-084912345678", "providerTxnId": "0912345678",
	  "snapshot": {"buyerEmail": "an@example.com", "buyerName": "Lê C", "card": {"number": "4111"}, "items": [{"otp": "123456", "seatLabel": "A-1", "email": "e@x.vn"}]},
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
	require.Equal(t, "N. V. A.", out["fullName"])
	require.Equal(t, "T. T. B.", out["buyer_name"])
	require.Equal(t, "Indie Night: Mây Lang Thang", out["eventTitle"])
	require.Equal(t, "Suất tối", out["showName"])
	require.Equal(t, "Nhà hát Lớn", out["venueName"])
	require.Equal(t, "Vé thường", out["ticketTypeName"])
	require.NotContains(t, out, "accessToken")
	require.Equal(t, "kept", out["notPaid"])
	require.Equal(t, "gửi tới c***@example.com rồi", out["note"])
	require.Equal(t, "d***@example.com", out["contact"])
	// prose: the phone is masked, the id next to it is not
	require.Equal(t, "khách gọi ***678 báo lỗi, đơn 01a23575-cc80-7e37-ac86-0912345678ab", out["reason"])
	// a value that is an id (no spaces) is never read as a phone
	require.Equal(t, "01a23575-cc80-7e37-ac86-084912345678", out["customerId"])
	require.Equal(t, "0912345678", out["providerTxnId"])
	snap := out["snapshot"].(map[string]any)
	require.Equal(t, "a***@example.com", snap["buyerEmail"])
	require.Equal(t, "L. C.", snap["buyerName"])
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

func TestMaskPathRules(t *testing.T) {
	in := `{"orderCode": "DT261204TFFZQK", "code": "TOP", "tickets": [{"code": "DY31QSN2WT", "zoneCode": "A", "ticketId": "t-1"}, {"code": "AB"}],
	  "ticket_types": [{"code": "VIP"}], "snapshot": {"tickets": [{"code": "NESTEDCODE"}]}, "tickets_code": "x"}`
	var v any
	require.NoError(t, json.Unmarshal([]byte(in), &v))
	out := Mask(v, Rule{Path: "tickets[].code", Mask: Tail(3)}).(map[string]any)
	tk := out["tickets"].([]any)
	require.Equal(t, "*******2WT", tk[0].(map[string]any)["code"])
	require.Equal(t, "A", tk[0].(map[string]any)["zoneCode"])
	require.Equal(t, "t-1", tk[0].(map[string]any)["ticketId"])
	require.Equal(t, "**", tk[1].(map[string]any)["code"])
	// only that path: the order code, a top-level code, a ticket type's code, a deeper tickets[] are not it
	require.Equal(t, "DT261204TFFZQK", out["orderCode"])
	require.Equal(t, "TOP", out["code"])
	require.Equal(t, "VIP", out["ticket_types"].([]any)[0].(map[string]any)["code"])
	require.Equal(t, "NESTEDCODE", out["snapshot"].(map[string]any)["tickets"].([]any)[0].(map[string]any)["code"])
	require.Equal(t, "x", out["tickets_code"])
	// the path compares keys by their words; a nested path works
	var w any
	require.NoError(t, json.Unmarshal([]byte(`{"Tickets": [{"Code": "DY31QSN2WT"}], "order_snapshot": {"buyer_note": "abcdef"}}`), &w))
	o2 := Mask(w, Rule{Path: "tickets[].code", Mask: Tail(3)}, Rule{Path: "orderSnapshot.buyerNote", Mask: Tail(1)}).(map[string]any)
	require.Equal(t, "*******2WT", o2["Tickets"].([]any)[0].(map[string]any)["Code"])
	require.Equal(t, "*****f", o2["order_snapshot"].(map[string]any)["buyer_note"])
}

func TestText(t *testing.T) {
	require.Equal(t, "550 mailbox a***@example.com unknown", Text("550 mailbox an@example.com unknown"))
	require.Equal(t, "no address here", Text("no address here"))
	require.Equal(t, "gọi ***678 hoặc ***321.", Text("gọi +84 912 345 678 hoặc 0987.654.321."))
	require.Equal(t, "mã 20261204123456 và 1234567", Text("mã 20261204123456 và 1234567")) // not a phone: wrong prefix / too short
	require.Equal(t, "ref-0912345678 x", Text("ref-0912345678 x"))                         // glued to an id
	require.Equal(t, "0912345678", Text("0912345678"))                                     // not prose: left alone
}

// HTTP material (GO-API-131 phase 2): what a header, a gateway parameter or a callback parameter may carry.
func TestDeniedHTTPMaterial(t *testing.T) {
	for _, k := range []string{"accessKey", "access_key", "jwt", "id_jwt", "bearer", "Bearer-Token", "nonce", "salt", "hmac", "hmacSha256",
		"sid", "Authorization", "Proxy-Authorization", "Cookie", "Set-Cookie", "vnp_SecureHash", "vnp_SecureHashType", "signature",
		"hashSecret", "vnp_HashSecret", "secretKey", "signingKey", "mac", "sig", "X-Sig", "partnerSecret", "X-Api-Key"} {
		require.True(t, Denied(k), k)
		require.True(t, DeniedHTTP(k), k)
	}
	// credentials only in HTTP material: in a domain event they are ordinary fields
	for _, k := range []string{"code", "Code", "sessionId", "session_id", "authCode"} {
		require.True(t, DeniedHTTP(k), k)
		require.False(t, Denied(k), k)
	}
	// kept in both: codes that are results or labels, ids, and words that only contain a short denied word
	for _, k := range []string{"resultCode", "vnp_ResponseCode", "errorCode", "order_code", "zone_code", "wrSessionId", "queueId", "requestId",
		"vnp_TxnRef", "transId", "salty", "basalt", "machine", "side", "inside", "announce", "state", "signal", "design", "idempotencyKeyHash", "subjectHash",
		"deviceHash", "providerTxnId", "admissionJti", "userAgent", "ip"} {
		require.False(t, DeniedHTTP(k), k)
	}
}

// The one keep-rule: signatureValid is the boolean verdict of a signature check, kept although "signature" is
// denied. Only as a boolean, only under that exact name.
func TestSignatureValidIsKeptAsABoolean(t *testing.T) {
	require.True(t, Kept("signatureValid"))
	require.True(t, Kept("signature_valid"))
	require.False(t, Denied("signatureValid"))
	require.False(t, DeniedHTTP("signature_valid"))
	for _, k := range []string{"signature", "signatureValue", "validSignature", "signatureValidUntil", "xSignatureValid"} {
		require.False(t, Kept(k), k)
		require.True(t, Denied(k), k)
	}
	in := map[string]any{"signatureValid": true, "signature": "abc", "nested": map[string]any{"signature_valid": false, "signature": "def"},
		"bad": map[string]any{"signatureValid": "the-signature-itself"}}
	for _, got := range []any{Mask(in), MaskHTTP(in)} {
		require.Equal(t, map[string]any{"signatureValid": true, "nested": map[string]any{"signature_valid": false}, "bad": map[string]any{}}, got)
	}
}

func TestMaskHTTPAndURL(t *testing.T) {
	in := map[string]any{"code": "oauth", "sessionId": "s", "resultCode": "00",
		"payUrl":  "https://user:pw@pay.example/pay?vnp_TxnRef=R1&vnp_SecureHash=abc&signature=x&token=t#frag",
		"tickets": []any{map[string]any{"code": "DY31QSN2WT"}}}
	require.Equal(t, map[string]any{"resultCode": "00", "payUrl": "https://pay.example/pay?vnp_TxnRef=R1", "tickets": []any{map[string]any{}}}, MaskHTTP(in))
	// the domain masking is unchanged: code and sessionId are kept there (a rule may mask a code by its path)
	got := Mask(in, Rule{Path: "tickets[].code", Mask: Tail(3)}).(map[string]any)
	require.Equal(t, "oauth", got["code"])
	require.Equal(t, "s", got["sessionId"])
	require.Equal(t, []any{map[string]any{"code": "*******2WT"}}, got["tickets"])
	require.Equal(t, "https://a.example/x", URL("https://a.example/x?%zz"))
	require.Equal(t, "http://[::1", URL("http://[::1?secret=1"), "a value that does not parse loses its query")
}
