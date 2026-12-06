package payments

import (
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/google/uuid"
)

// MoMo adapter (02 §8.3, MoMo Payment Gateway API v2, captureWallet). Gateway details follow MoMo's public
// docs (developers.momo.vn) and must be re-checked with sandbox credentials before going live.
//
// Signature: hex HMAC-SHA256(secretKey, raw), raw = "k1=v1&k2=v2…" over the documented fields sorted a→z,
// values NOT URL-encoded. orderId = provider_ref, requestId = attemptId: the gateway refuses a second create
// with the same ids after a crash.

type MoMoConfig struct {
	PartnerCode, AccessKey, SecretKey string
	Endpoint                          string // https://test-payment.momo.vn (paths /v2/gateway/api/…)
	PublicBaseURL                     string // ipnUrl = base + /v1/payments/momo/ipn; redirectUrl = base (or Attempt.ReturnBase) + …/return
	HTTP                              *http.Client
}

type MoMo struct {
	c    MoMoConfig
	http *http.Client
	now  func() time.Time
}

func NewMoMo(c MoMoConfig) *MoMo {
	h := c.HTTP
	if h == nil {
		h = newHTTPClient()
	}
	return &MoMo{c: c, http: h, now: time.Now}
}

func (m *MoMo) Method() Method { return MethodMoMo }

// raw builds the signed string: accessKey plus the given fields, keys sorted a→z.
func (m *MoMo) raw(fields map[string]string) string {
	all := map[string]string{"accessKey": m.c.AccessKey}
	for k, v := range fields {
		all[k] = v
	}
	keys := make([]string, 0, len(all))
	for k := range all {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	parts := make([]string, len(keys))
	for i, k := range keys {
		parts[i] = k + "=" + all[k]
	}
	return strings.Join(parts, "&")
}

func (m *MoMo) sign(fields map[string]string) string {
	h := hmac.New(sha256.New, []byte(m.c.SecretKey))
	h.Write([]byte(m.raw(fields)))
	return hex.EncodeToString(h.Sum(nil))
}

func (m *MoMo) url(path string) string { return strings.TrimRight(m.c.Endpoint, "/") + path }

func (m *MoMo) base() string { return strings.TrimRight(m.c.PublicBaseURL, "/") }

// CreatePayment calls /v2/gateway/api/create (captureWallet). orderExpireTime (minutes) ends with the hold.
func (m *MoMo) CreatePayment(ctx context.Context, a Attempt) (string, error) {
	reqID := a.ProviderRequestID
	if reqID == "" {
		reqID = a.ID
	}
	f := map[string]string{
		"amount":      strconv.FormatInt(a.Amount, 10),
		"extraData":   base64.StdEncoding.EncodeToString([]byte(`{"attemptId":"` + a.ID + `"}`)),
		"ipnUrl":      m.base() + "/v1/payments/momo/ipn",
		"orderId":     a.ProviderRef,
		"orderInfo":   orderInfo(a),
		"partnerCode": m.c.PartnerCode,
		"redirectUrl": returnBase(a, m.c.PublicBaseURL) + "/v1/payments/momo/return",
		"requestId":   reqID,
		"requestType": "captureWallet",
	}
	mins := int(a.ExpiresAt.Sub(m.now()) / time.Minute)
	if mins < 1 {
		mins = 1
	}
	body := map[string]any{"partnerCode": m.c.PartnerCode, "requestId": reqID, "amount": a.Amount, "orderId": a.ProviderRef,
		"orderInfo": f["orderInfo"], "redirectUrl": f["redirectUrl"], "ipnUrl": f["ipnUrl"], "requestType": f["requestType"],
		"extraData": f["extraData"], "lang": "vi", "orderExpireTime": mins, "signature": m.sign(f)}
	resp, err := postJSON(ctx, m.http, m.url("/v2/gateway/api/create"), body)
	if err != nil {
		return "", fmt.Errorf("momo create: %w", err)
	}
	if resp["resultCode"] != "0" || resp["payUrl"] == "" {
		return "", fmt.Errorf("momo create: resultCode %s %s", resp["resultCode"], resp["message"])
	}
	return resp["payUrl"], nil
}

var momoIPNFields = []string{"amount", "extraData", "message", "orderId", "orderInfo", "orderType", "partnerCode",
	"payType", "requestId", "responseTime", "resultCode", "transId"}

// momoOutcome: 0 success; 1000 (waiting for the user), 7000 / 7002 (processing), 9000 (authorized, two-step
// capture we do not use) pending; anything else failed.
func momoOutcome(code string) Outcome {
	switch code {
	case "0":
		return OutcomeSuccess
	case "1000", "7000", "7002", "9000":
		return OutcomePending
	}
	return OutcomeFailed
}

// momoNotPaidCodes are the pending resultCodes meaning the buyer paid nothing (R2 exemption after the
// attempt's expiry, notPaidPendingKeys): 1000 (waiting for the user to confirm) and 42 (query: order not
// found / invalid). 7000 / 7002 (processing) and 9000 (authorized) mean money is taken or in flight: reported.
var momoNotPaidCodes = []string{"1000", "42"}

// VerifyCallback verifies an IPN (JSON body flattened to values) or a redirect query string.
func (m *MoMo) VerifyCallback(q url.Values) (VerifiedResult, error) {
	f := make(map[string]string, len(momoIPNFields))
	for _, k := range momoIPNFields {
		f[k] = q.Get(k)
	}
	if !verifyHex(q.Get("signature"), m.sign(f)) {
		return VerifiedResult{}, ErrBadSignature
	}
	if f["partnerCode"] != m.c.PartnerCode {
		return VerifiedResult{}, fmt.Errorf("%w: partner code", ErrBadSignature)
	}
	amount, err := strconv.ParseInt(f["amount"], 10, 64)
	if err != nil || amount < 0 {
		return VerifiedResult{}, fmt.Errorf("momo: bad amount %q", f["amount"])
	}
	r := VerifiedResult{Provider: MethodMoMo, ProviderRef: f["orderId"], ProviderTxnID: f["transId"],
		Outcome: momoOutcome(f["resultCode"]), Amount: amount, ResultCode: f["resultCode"], Message: f["message"], Raw: flatten(q)}
	if r.ProviderTxnID == "0" {
		r.ProviderTxnID = ""
	}
	if pt := payerPart(f["payType"]); pt != "" {
		r.PayerFingerprint = "momo/" + pt
	}
	return r, nil
}

// IPNResponse (02 §4.2): 204 for every recorded outcome (MoMo has no amount-mismatch code), 400 on a bad
// signature, 500 on an internal error so MoMo retries.
func (m *MoMo) IPNResponse(_ ApplyOutcome, err error) (int, []byte) {
	switch {
	case errors.Is(err, ErrBadSignature):
		return http.StatusBadRequest, nil
	case err != nil:
		return http.StatusInternalServerError, nil
	}
	return http.StatusNoContent, nil
}

// verifyResponse checks the signature of a query / refund response: hex HMAC-SHA256 over accessKey plus every
// scalar field except signature, keys a→z (arrays such as refundTrans are not signed). A missing or wrong
// signature is ErrBadSignature: the answer is not trusted (gateway detail to confirm in the sandbox) — except
// an unsigned error answer (no signature, resultCode ≠ 0): a *GatewayError, retried like a timeout.
func (m *MoMo) verifyResponse(op string, raw map[string]any) error {
	if toString(raw["signature"]) == "" && toString(raw["resultCode"]) != "0" {
		return &GatewayError{Provider: MethodMoMo, Op: op, Code: toString(raw["resultCode"]), Message: toString(raw["message"])}
	}
	f := map[string]string{}
	for k, v := range raw {
		switch v.(type) {
		case []any, map[string]any:
			continue
		}
		if k != "signature" {
			f[k] = toString(v)
		}
	}
	if !verifyHex(toString(raw["signature"]), m.sign(f)) {
		return fmt.Errorf("momo response: %w", ErrBadSignature)
	}
	return nil
}

// query calls /v2/gateway/api/query for the attempt's orderId.
func (m *MoMo) query(ctx context.Context, a Attempt) (map[string]any, error) {
	reqID := uuid.NewString()
	f := map[string]string{"orderId": a.ProviderRef, "partnerCode": m.c.PartnerCode, "requestId": reqID}
	resp, err := postJSONRaw(ctx, m.http, m.url("/v2/gateway/api/query"), map[string]any{"partnerCode": m.c.PartnerCode,
		"requestId": reqID, "orderId": a.ProviderRef, "lang": "vi", "signature": m.sign(f)})
	if err != nil {
		return nil, fmt.Errorf("momo query: %w", err)
	}
	if err := m.verifyResponse("query", resp); err != nil {
		return nil, err
	}
	return resp, nil
}

// Query: 42 (order not found: the buyer never confirmed) → PENDING; 10/11/12/99 (maintenance, access,
// unknown) → error, retried.
func (m *MoMo) Query(ctx context.Context, a Attempt) (VerifiedResult, error) {
	raw, err := m.query(ctx, a)
	if err != nil {
		return VerifiedResult{}, err
	}
	resp := map[string]string{}
	for k, v := range raw {
		resp[k] = toString(v)
	}
	r := VerifiedResult{Provider: MethodMoMo, ProviderRef: a.ProviderRef, Source: SourceQuery, Raw: redactMap(resp),
		ResultCode: resp["resultCode"], Message: resp["message"]}
	switch code := resp["resultCode"]; code {
	case "42":
		r.Outcome = OutcomePending
		return r, nil
	case "10", "11", "12", "99":
		return VerifiedResult{}, fmt.Errorf("momo query: resultCode %s", code)
	default:
		r.Outcome = momoOutcome(code)
	}
	if resp["orderId"] != a.ProviderRef {
		return VerifiedResult{}, fmt.Errorf("momo query: orderId mismatch")
	}
	if p := resp["partnerCode"]; p != "" && p != m.c.PartnerCode {
		return VerifiedResult{}, fmt.Errorf("momo query: partner mismatch")
	}
	if r.Amount, err = strconv.ParseInt(resp["amount"], 10, 64); err != nil {
		return VerifiedResult{}, fmt.Errorf("momo query: bad amount %q", resp["amount"])
	}
	r.ProviderTxnID = resp["transId"]
	if r.ProviderTxnID == "0" {
		r.ProviderTxnID = ""
	}
	if pt := payerPart(resp["payType"]); pt != "" {
		r.PayerFingerprint = "momo/" + pt
	}
	return r, nil
}

func momoRefundStatus(code string) (RefundStatus, bool) {
	switch code {
	case "0":
		return RefundSucceeded, false
	case "1000", "7000", "7002":
		return RefundProcessing, false
	case "10", "11", "12", "99":
		return RefundFailed, false
	}
	return RefundFailed, true
}

// Refund calls /v2/gateway/api/refund: orderId = the refund's own ref, requestId = refund.id.
func (m *MoMo) Refund(ctx context.Context, rq RefundReq) (RefundResult, error) {
	transID, err := strconv.ParseInt(rq.Attempt.ProviderTxnID, 10, 64)
	if err != nil {
		return RefundResult{Status: RefundFailed, Permanent: true, Message: "no MoMo transId on the attempt"}, nil
	}
	desc := "Hoan tien " + rq.Attempt.ProviderRef
	f := map[string]string{"amount": strconv.FormatInt(rq.Amount, 10), "description": desc, "orderId": rq.RefundRef,
		"partnerCode": m.c.PartnerCode, "requestId": rq.RefundID, "transId": rq.Attempt.ProviderTxnID}
	raw, err := postJSONRaw(ctx, m.http, m.url("/v2/gateway/api/refund"), map[string]any{"partnerCode": m.c.PartnerCode,
		"orderId": rq.RefundRef, "requestId": rq.RefundID, "amount": rq.Amount, "transId": transID, "lang": "vi",
		"description": desc, "signature": m.sign(f)})
	if err != nil {
		return RefundResult{}, fmt.Errorf("momo refund: %w", err)
	}
	if err := m.verifyResponse("refund", raw); err != nil {
		return RefundResult{}, err
	}
	resp := map[string]string{}
	for k, v := range raw {
		resp[k] = toString(v)
	}
	st, perm := momoRefundStatus(resp["resultCode"])
	return RefundResult{Status: st, Permanent: perm, ProviderRefundTxnID: resp["transId"], ResultCode: resp["resultCode"],
		Message: resp["message"], Raw: redactMap(resp)}, nil
}

// QueryRefund reads the original order's refundTrans (query API) for this refund's orderId.
func (m *MoMo) QueryRefund(ctx context.Context, rq RefundReq) (RefundResult, error) {
	raw, err := m.query(ctx, rq.Attempt)
	if err != nil {
		return RefundResult{}, err
	}
	if code := toString(raw["resultCode"]); code == "10" || code == "11" || code == "12" || code == "99" {
		return RefundResult{}, fmt.Errorf("momo query: resultCode %s", code)
	}
	list, _ := raw["refundTrans"].([]any)
	for _, it := range list {
		e, ok := it.(map[string]any)
		if !ok || toString(e["orderId"]) != rq.RefundRef {
			continue
		}
		code := toString(e["resultCode"])
		st, _ := momoRefundStatus(code)
		// a refund the gateway recorded as failed cannot be re-sent with the same orderId: hand it to staff
		return RefundResult{Status: st, Permanent: st == RefundFailed, ProviderRefundTxnID: toString(e["transId"]), ResultCode: code}, nil
	}
	return RefundResult{Status: RefundNotFound}, nil
}
