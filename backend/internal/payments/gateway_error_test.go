package payments

// GO-API-127 P2 (sandbox finding B3): an unsigned error answer of a gateway's merchant API is a gateway error
// (retryable, carries the code and message), never ErrBadSignature. A signed answer must still verify, and an
// unsigned answer that claims success is never trusted.

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"
)

// fixedJSON is a fake merchant API that answers body to every request.
func fixedJSON(t *testing.T, body map[string]any) string {
	t.Helper()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		_ = json.NewEncoder(w).Encode(body)
	}))
	t.Cleanup(srv.Close)
	return srv.URL
}

func requireGatewayError(t *testing.T, err error, code string) {
	t.Helper()
	require.Error(t, err)
	require.False(t, errors.Is(err, ErrBadSignature), "an unsigned error answer is not a bad signature: %v", err)
	var ge *GatewayError
	require.True(t, errors.As(err, &ge), "want *GatewayError, got %T %v", err, err)
	require.Equal(t, code, ge.Code)
	require.Contains(t, err.Error(), code)
}

func TestVNPayUnsignedErrorIsGatewayError(t *testing.T) {
	// what the sandbox answers today to every complete querydr / refund (report 2026-12-03, Q)
	v := testVNPay(fixedJSON(t, map[string]any{"vnp_ResponseCode": "99", "vnp_Message": "Unexpected error"}))
	a := testAttempt()
	a.ProviderTxnID = "14226112"
	_, err := v.Query(context.Background(), a)
	requireGatewayError(t, err, "99")
	require.Contains(t, err.Error(), "Unexpected error")
	req := RefundReq{RefundID: "0190f2c4-0000-7000-8000-000000000001", RefundRef: "0190f2c4000070008000000000000001",
		Attempt: a, Amount: 1_500_000, Full: true}
	_, err = v.Refund(context.Background(), req)
	requireGatewayError(t, err, "99")
	_, err = v.QueryRefund(context.Background(), req)
	requireGatewayError(t, err, "99")
}

func TestVNPayUnsignedSuccessIsBadSignature(t *testing.T) {
	v := testVNPay(fixedJSON(t, map[string]any{"vnp_ResponseCode": "00", "vnp_TxnRef": "ABCDEFGHIJKLMNOPQRST",
		"vnp_TmnCode": "DTICKET1", "vnp_Amount": "150000000", "vnp_TransactionStatus": "00"}))
	_, err := v.Query(context.Background(), testAttempt())
	require.ErrorIs(t, err, ErrBadSignature)
}

func TestVNPaySignedWrongHashIsBadSignature(t *testing.T) {
	v := testVNPay(fixedJSON(t, map[string]any{"vnp_ResponseCode": "99", "vnp_Message": "Unexpected error",
		"vnp_SecureHash": "00"}))
	_, err := v.Query(context.Background(), testAttempt())
	require.ErrorIs(t, err, ErrBadSignature)
}

func TestMoMoUnsignedErrorIsGatewayError(t *testing.T) {
	m := testMoMo(fixedJSON(t, map[string]any{"resultCode": 99, "message": "Unknown error"}))
	a := momoAttempt()
	a.ProviderTxnID = "4088878653"
	_, err := m.Query(context.Background(), a)
	requireGatewayError(t, err, "99")
	req := RefundReq{RefundID: "0190f2c4-0000-7000-8000-000000000001", RefundRef: "0190f2c4000070008000000000000001",
		Attempt: a, Amount: 1_500_000, Full: true}
	_, err = m.Refund(context.Background(), req)
	requireGatewayError(t, err, "99")
	_, err = m.QueryRefund(context.Background(), req)
	requireGatewayError(t, err, "99")

	// an unsigned answer claiming success is not trusted
	m = testMoMo(fixedJSON(t, map[string]any{"resultCode": 0, "message": "Thành công.", "orderId": a.ProviderRef}))
	_, err = m.Query(context.Background(), a)
	require.ErrorIs(t, err, ErrBadSignature)
}

// review: VNPay querydr 91 (transaction not found) is "nothing paid" only when signed; unsigned it is a
// gateway error (go-live: confirm real VNPay signs its 91 answer).
func TestVNPayQuery91SignedOrNot(t *testing.T) {
	signed := map[string]any{"vnp_ResponseId": "R1", "vnp_Command": "querydr", "vnp_ResponseCode": "91",
		"vnp_Message": "Not found", "vnp_TmnCode": "DTICKET1", "vnp_TxnRef": "ABCDEFGHIJKLMNOPQRST"}
	parts := make([]string, len(vnpQueryResponseFields))
	for i, f := range vnpQueryResponseFields {
		if v, ok := signed[f]; ok {
			parts[i] = v.(string)
		}
	}
	signed["vnp_SecureHash"] = hmac512(strings.Join(parts, "|"))
	r, err := testVNPay(fixedJSON(t, signed)).Query(context.Background(), testAttempt())
	require.NoError(t, err)
	require.Equal(t, OutcomePending, r.Outcome)
	require.Equal(t, "91", r.ResultCode)

	_, err = testVNPay(fixedJSON(t, map[string]any{"vnp_ResponseCode": "91", "vnp_Message": "Not found"})).
		Query(context.Background(), testAttempt())
	requireGatewayError(t, err, "91")
}
