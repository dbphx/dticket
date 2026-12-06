package payments

import (
	"bytes"
	"context"
	"crypto/hmac"
	"crypto/sha512"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/google/uuid"
)

// VNPay adapter (02 §8.2, VNPay API v2.1.0). Everything gateway-specific below follows VNPay's public
// integration docs and sample code; it must be re-checked against the current docs with sandbox
// credentials before going live (02 §8.2 "cần xác minh").
//
// Signing (pay URL, IPN, return): vnp_SecureHash = hex HMAC-SHA512(hashSecret, data), data = every vnp_*
// parameter except vnp_SecureHash / vnp_SecureHashType with a non-empty value, sorted by name, joined as
// k=v with '&', keys and values URL-encoded the way VNPay's PHP sample does (urlencode: space → '+').
// querydr / refund (merchant_webapi): the hash is over a fixed field order joined with '|' (not sorted).

type VNPayConfig struct {
	TmnCode, HashSecret string
	PayURL              string // https://<host>/paymentv2/vpcpay.html
	APIURL              string // https://<host>/merchant_webapi/api/transaction
	PublicBaseURL       string // our public origin: return URL = base (or Attempt.ReturnBase) + /v1/payments/vnpay/return
	HTTP                *http.Client
}

type VNPay struct {
	c    VNPayConfig
	http *http.Client
	now  func() time.Time
}

func NewVNPay(c VNPayConfig) *VNPay {
	h := c.HTTP
	if h == nil {
		h = newHTTPClient()
	}
	return &VNPay{c: c, http: h, now: time.Now}
}

func (v *VNPay) Method() Method { return MethodVNPay }

const vnpVersion = "2.1.0"

func vnpDate(t time.Time) string { return t.In(vnZone).Format("20060102150405") }

// phpURLEncode is PHP's urlencode, which VNPay's sample signs with: alphanumerics and -_. kept, space → '+',
// every other byte %XX (upper case).
func phpURLEncode(s string) string {
	var b strings.Builder
	for i := 0; i < len(s); i++ {
		c := s[i]
		switch {
		case c >= 'a' && c <= 'z', c >= 'A' && c <= 'Z', c >= '0' && c <= '9', c == '-', c == '_', c == '.':
			b.WriteByte(c)
		case c == ' ':
			b.WriteByte('+')
		default:
			fmt.Fprintf(&b, "%%%02X", c)
		}
	}
	return b.String()
}

// vnpHashData is the signed string of a parameter set (see the package comment above).
func vnpHashData(q url.Values) string {
	keys := make([]string, 0, len(q))
	for k := range q {
		if strings.HasPrefix(k, "vnp_") && k != "vnp_SecureHash" && k != "vnp_SecureHashType" && q.Get(k) != "" {
			keys = append(keys, k)
		}
	}
	sort.Strings(keys)
	parts := make([]string, len(keys))
	for i, k := range keys {
		parts[i] = phpURLEncode(k) + "=" + phpURLEncode(q.Get(k))
	}
	return strings.Join(parts, "&")
}

func (v *VNPay) sign(data string) string {
	m := hmac.New(sha512.New, []byte(v.c.HashSecret))
	m.Write([]byte(data))
	return hex.EncodeToString(m.Sum(nil))
}

// verifyHex compares a received hex signature with the expected one in constant time (case-insensitive).
func verifyHex(got, want string) bool {
	g, err := hex.DecodeString(strings.ToLower(strings.TrimSpace(got)))
	if err != nil || len(g) == 0 {
		return false
	}
	w, _ := hex.DecodeString(want)
	return hmac.Equal(g, w)
}

func clientIP(a Attempt) string {
	if a.ClientIP != "" {
		return a.ClientIP
	}
	return "127.0.0.1"
}

func orderInfo(a Attempt) string { return "Thanh toan don " + a.OrderCode }

// CreatePayment signs the pay URL (no API call). vnp_ExpireDate = the hold's expiry (02 §3.1).
func (v *VNPay) CreatePayment(_ context.Context, a Attempt) (string, error) {
	q := url.Values{}
	q.Set("vnp_Version", vnpVersion)
	q.Set("vnp_Command", "pay")
	q.Set("vnp_TmnCode", v.c.TmnCode)
	q.Set("vnp_Amount", strconv.FormatInt(a.Amount*100, 10))
	q.Set("vnp_CurrCode", "VND")
	q.Set("vnp_TxnRef", a.ProviderRef)
	q.Set("vnp_OrderInfo", orderInfo(a))
	q.Set("vnp_OrderType", "other")
	q.Set("vnp_Locale", "vn")
	q.Set("vnp_ReturnUrl", returnBase(a, v.c.PublicBaseURL)+"/v1/payments/vnpay/return")
	q.Set("vnp_IpAddr", clientIP(a))
	q.Set("vnp_CreateDate", vnpDate(a.ProviderCreatedAt))
	q.Set("vnp_ExpireDate", vnpDate(a.ExpiresAt))
	data := vnpHashData(q)
	return v.c.PayURL + "?" + data + "&vnp_SecureHash=" + v.sign(data), nil
}

// vnpOutcome maps (vnp_ResponseCode, vnp_TransactionStatus): 00/00 success; status 01 (not completed) or 07
// (money taken, flagged suspicious) pending until a query / reconciliation decides; anything else failed
// (24 = the customer cancelled on the gateway page).
func vnpOutcome(rc, ts string) Outcome {
	switch {
	case rc == "00" && ts == "00":
		return OutcomeSuccess
	case ts == "01" || ts == "07" || rc == "07":
		return OutcomePending
	}
	return OutcomeFailed
}

// vnpNotPaidCodes are the pending ResultCodes meaning the buyer paid nothing (R2 exemption after the
// attempt's expiry, notPaidPendingKeys): querydr ResponseCode 91 (transaction not found) and querydr
// TransactionStatus 01 (not completed). Every other pending code stays reported: 07 (money taken, flagged
// suspicious), and an IPN / return pending result, whose ResultCode is vnp_ResponseCode (00 / 07 …) and does
// not tell 01 from 07 (fail toward alerting).
var vnpNotPaidCodes = []string{"91", "01"}

func vnpAmount(s string) (int64, error) {
	n, err := strconv.ParseInt(s, 10, 64)
	if err != nil || n < 0 || n%100 != 0 {
		return 0, fmt.Errorf("vnpay: bad vnp_Amount %q", s)
	}
	return n / 100, nil
}

func flatten(q url.Values) map[string]string {
	m := make(map[string]string, len(q))
	for k := range q {
		m[k] = redactParam(k, q.Get(k))
	}
	return m
}

// VerifyCallback verifies an IPN / return query string: signature, then merchant code (05 §6.6).
func (v *VNPay) VerifyCallback(q url.Values) (VerifiedResult, error) {
	if !verifyHex(q.Get("vnp_SecureHash"), v.sign(vnpHashData(q))) {
		return VerifiedResult{}, ErrBadSignature
	}
	if q.Get("vnp_TmnCode") != v.c.TmnCode {
		return VerifiedResult{}, fmt.Errorf("%w: merchant code", ErrBadSignature)
	}
	amount, err := vnpAmount(q.Get("vnp_Amount"))
	if err != nil {
		return VerifiedResult{}, err
	}
	r := VerifiedResult{Provider: MethodVNPay, ProviderRef: q.Get("vnp_TxnRef"), ProviderTxnID: q.Get("vnp_TransactionNo"),
		Outcome: vnpOutcome(q.Get("vnp_ResponseCode"), q.Get("vnp_TransactionStatus")), Amount: amount,
		ResultCode: q.Get("vnp_ResponseCode"), Raw: flatten(q)}
	if r.ProviderTxnID == "0" { // VNPay sends 0 when no transaction exists (cancelled before paying)
		r.ProviderTxnID = ""
	}
	r.PayerFingerprint = vnpFingerprint(q.Get("vnp_BankCode"), q.Get("vnp_CardType"), q.Get("vnp_CardNumber"))
	return r, nil
}

// vnpFingerprint: bank / card type / masked card (MaskCard: never a full PAN), as far as VNPay sent them.
func vnpFingerprint(bank, cardType, card string) string {
	bc := payerPart(bank)
	if bc == "" {
		return ""
	}
	fp := bc
	if ct := payerPart(cardType); ct != "" {
		fp += "/" + ct
		if cn := MaskCard(card); cn != "" {
			fp += "/" + cn
		}
	}
	return fp
}

type vnpIPNBody struct {
	RspCode string `json:"RspCode"`
	Message string `json:"Message"`
}

// IPNResponse (02 §4.2, §8.2): APPLIED / LATE / REFUNDED / FAILED → 00 (we recorded the result), DUPLICATE →
// 02, NOT_FOUND → 01, AMOUNT_MISMATCH → 04, bad signature → 97, internal error → 99 (VNPay retries).
func (v *VNPay) IPNResponse(res ApplyOutcome, err error) (int, []byte) {
	b := vnpIPNBody{"00", "Confirm Success"}
	switch {
	case errors.Is(err, ErrBadSignature):
		b = vnpIPNBody{"97", "Invalid signature"}
	case err != nil:
		b = vnpIPNBody{"99", "Unknown error"}
	case res == Duplicate:
		b = vnpIPNBody{"02", "Order already confirmed"}
	case res == NotFound:
		b = vnpIPNBody{"01", "Order not found"}
	case res == AmountMismatch:
		b = vnpIPNBody{"04", "Invalid amount"}
	}
	body, _ := json.Marshal(b)
	return http.StatusOK, body
}

// Field orders of the merchant_webapi response hashes.
var (
	vnpQueryResponseFields = []string{"vnp_ResponseId", "vnp_Command", "vnp_ResponseCode", "vnp_Message", "vnp_TmnCode",
		"vnp_TxnRef", "vnp_Amount", "vnp_BankCode", "vnp_PayDate", "vnp_TransactionNo", "vnp_TransactionType",
		"vnp_TransactionStatus", "vnp_OrderInfo", "vnp_PromotionCode", "vnp_PromotionAmount"}
	vnpRefundResponseFields = []string{"vnp_ResponseId", "vnp_Command", "vnp_ResponseCode", "vnp_Message", "vnp_TmnCode",
		"vnp_TxnRef", "vnp_Amount", "vnp_BankCode", "vnp_PayDate", "vnp_TransactionNo", "vnp_TransactionType",
		"vnp_TransactionStatus", "vnp_OrderInfo"}
)

func requestID() string { return strings.ReplaceAll(uuid.NewString(), "-", "") }

// api posts one merchant_webapi request: fields + vnp_SecureHash over hashFields joined by '|'; the response
// hash over respFields is verified.
func (v *VNPay) api(ctx context.Context, req map[string]string, hashFields, respFields []string) (map[string]string, error) {
	parts := make([]string, len(hashFields))
	for i, f := range hashFields {
		parts[i] = req[f]
	}
	req["vnp_SecureHash"] = v.sign(strings.Join(parts, "|"))
	resp, err := postJSON(ctx, v.http, v.c.APIURL, req)
	if err != nil {
		return nil, fmt.Errorf("vnpay %s: %w", req["vnp_Command"], err)
	}
	if resp["vnp_SecureHash"] == "" && resp["vnp_ResponseCode"] != "00" {
		// an unsigned error answer (the sandbox's "99 Unexpected error"): the gateway failed, nothing was forged.
		// Retried like a timeout; its content decides nothing. An unsigned "00" is never trusted (below).
		return nil, &GatewayError{Provider: MethodVNPay, Op: req["vnp_Command"], Code: resp["vnp_ResponseCode"], Message: resp["vnp_Message"]}
	}
	parts = make([]string, len(respFields))
	for i, f := range respFields {
		parts[i] = resp[f]
	}
	if !verifyHex(resp["vnp_SecureHash"], v.sign(strings.Join(parts, "|"))) {
		return nil, fmt.Errorf("vnpay %s: %w (response)", req["vnp_Command"], ErrBadSignature)
	}
	return resp, nil
}

// Query is querydr. ResponseCode 91 (transaction not found: the buyer never paid) → PENDING.
func (v *VNPay) Query(ctx context.Context, a Attempt) (VerifiedResult, error) {
	req := map[string]string{"vnp_RequestId": requestID(), "vnp_Version": vnpVersion, "vnp_Command": "querydr",
		"vnp_TmnCode": v.c.TmnCode, "vnp_TxnRef": a.ProviderRef, "vnp_OrderInfo": "Truy van " + a.ProviderRef,
		"vnp_TransactionDate": vnpDate(a.ProviderCreatedAt), "vnp_CreateDate": vnpDate(v.now()), "vnp_IpAddr": clientIP(a)}
	resp, err := v.api(ctx, req, []string{"vnp_RequestId", "vnp_Version", "vnp_Command", "vnp_TmnCode", "vnp_TxnRef",
		"vnp_TransactionDate", "vnp_CreateDate", "vnp_IpAddr", "vnp_OrderInfo"}, vnpQueryResponseFields)
	if err != nil {
		return VerifiedResult{}, err
	}
	r := VerifiedResult{Provider: MethodVNPay, ProviderRef: a.ProviderRef, Source: SourceQuery, Raw: redactMap(resp),
		ResultCode: resp["vnp_ResponseCode"], Message: resp["vnp_Message"]}
	switch resp["vnp_ResponseCode"] {
	case "00":
	case "91":
		r.Outcome = OutcomePending
		return r, nil
	default:
		return VerifiedResult{}, fmt.Errorf("vnpay querydr: response code %s", resp["vnp_ResponseCode"])
	}
	if resp["vnp_TxnRef"] != a.ProviderRef || resp["vnp_TmnCode"] != v.c.TmnCode {
		return VerifiedResult{}, fmt.Errorf("vnpay querydr: reference / merchant mismatch")
	}
	if r.Amount, err = vnpAmount(resp["vnp_Amount"]); err != nil {
		return VerifiedResult{}, err
	}
	r.ProviderTxnID = resp["vnp_TransactionNo"]
	if r.ProviderTxnID == "0" {
		r.ProviderTxnID = ""
	}
	r.Outcome = vnpOutcome("00", resp["vnp_TransactionStatus"])
	r.ResultCode = resp["vnp_TransactionStatus"]
	r.PayerFingerprint = vnpFingerprint(resp["vnp_BankCode"], resp["vnp_CardType"], resp["vnp_CardNumber"])
	return r, nil
}

// Refund calls refund with vnp_RequestId = the refund's ref (one per refund). 02 = full, 03 = partial.
func (v *VNPay) Refund(ctx context.Context, rq RefundReq) (RefundResult, error) {
	tt := "03"
	if rq.Full {
		tt = "02"
	}
	by := rq.CreatedBy
	if by == "" {
		by = "system"
	}
	req := map[string]string{"vnp_RequestId": rq.RefundRef, "vnp_Version": vnpVersion, "vnp_Command": "refund",
		"vnp_TmnCode": v.c.TmnCode, "vnp_TransactionType": tt, "vnp_TxnRef": rq.Attempt.ProviderRef,
		"vnp_Amount": strconv.FormatInt(rq.Amount*100, 10), "vnp_OrderInfo": "Hoan tien " + rq.Attempt.ProviderRef,
		"vnp_TransactionNo": rq.Attempt.ProviderTxnID, "vnp_TransactionDate": vnpDate(rq.Attempt.ProviderCreatedAt),
		"vnp_CreateBy": by, "vnp_CreateDate": vnpDate(v.now()), "vnp_IpAddr": clientIP(rq.Attempt)}
	resp, err := v.api(ctx, req, []string{"vnp_RequestId", "vnp_Version", "vnp_Command", "vnp_TmnCode",
		"vnp_TransactionType", "vnp_TxnRef", "vnp_Amount", "vnp_TransactionNo", "vnp_TransactionDate", "vnp_CreateBy",
		"vnp_CreateDate", "vnp_IpAddr", "vnp_OrderInfo"}, vnpRefundResponseFields)
	if err != nil {
		return RefundResult{}, err
	}
	out := RefundResult{ResultCode: resp["vnp_ResponseCode"], Message: resp["vnp_Message"], Raw: redactMap(resp),
		ProviderRefundTxnID: resp["vnp_TransactionNo"]}
	switch resp["vnp_ResponseCode"] {
	case "00":
		out.Status = RefundSucceeded
	case "94": // a request for this refund is already being processed
		out.Status = RefundProcessing
	case "02", "03", "97", "99": // merchant/format/signature/unknown: may pass on retry
		out.Status = RefundFailed
	default: // 91 not found, 93 invalid amount, 95 not refundable, …: no retry helps
		out.Status, out.Permanent = RefundFailed, true
	}
	return out, nil
}

// QueryRefund reads the original transaction (querydr): a refund transaction type (02/03) with status 00 or
// 06 (sent to the bank) → SUCCEEDED, 05 → PROCESSING, 09 (refund rejected) → FAILED for good; otherwise no
// refund is recorded → NOT_FOUND.
func (v *VNPay) QueryRefund(ctx context.Context, rq RefundReq) (RefundResult, error) {
	req := map[string]string{"vnp_RequestId": requestID(), "vnp_Version": vnpVersion, "vnp_Command": "querydr",
		"vnp_TmnCode": v.c.TmnCode, "vnp_TxnRef": rq.Attempt.ProviderRef, "vnp_OrderInfo": "Truy van " + rq.Attempt.ProviderRef,
		"vnp_TransactionDate": vnpDate(rq.Attempt.ProviderCreatedAt), "vnp_CreateDate": vnpDate(v.now()),
		"vnp_IpAddr": clientIP(rq.Attempt)}
	resp, err := v.api(ctx, req, []string{"vnp_RequestId", "vnp_Version", "vnp_Command", "vnp_TmnCode", "vnp_TxnRef",
		"vnp_TransactionDate", "vnp_CreateDate", "vnp_IpAddr", "vnp_OrderInfo"}, vnpQueryResponseFields)
	if err != nil {
		return RefundResult{}, err
	}
	out := RefundResult{ResultCode: resp["vnp_TransactionStatus"], Message: resp["vnp_Message"], Raw: redactMap(resp), Status: RefundNotFound}
	if resp["vnp_ResponseCode"] != "00" {
		return RefundResult{}, fmt.Errorf("vnpay querydr: response code %s", resp["vnp_ResponseCode"])
	}
	switch ts := resp["vnp_TransactionStatus"]; {
	case ts == "05":
		out.Status = RefundProcessing
	case ts == "09":
		out.Status, out.Permanent = RefundFailed, true
	case ts == "06", (ts == "00" && (resp["vnp_TransactionType"] == "02" || resp["vnp_TransactionType"] == "03")):
		out.Status = RefundSucceeded
	}
	return out, nil
}

// postJSON posts body as JSON and decodes a flat JSON object response; numbers keep their text.
func postJSON(ctx context.Context, c *http.Client, u string, body any) (map[string]string, error) {
	raw, err := postJSONRaw(ctx, c, u, body)
	if err != nil {
		return nil, err
	}
	out := map[string]string{}
	for k, v := range raw {
		out[k] = toString(v)
	}
	return out, nil
}

func postJSONRaw(ctx context.Context, c *http.Client, u string, body any) (map[string]any, error) {
	b, err := json.Marshal(body)
	if err != nil {
		return nil, err
	}
	ctx, cancel := context.WithTimeout(ctx, gatewayTimeout)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, u, bytes.NewReader(b))
	if err != nil {
		return nil, err
	}
	req.Header.Set("Content-Type", "application/json; charset=utf-8")
	resp, err := c.Do(req)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	data, err := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
	if err != nil {
		return nil, err
	}
	if resp.StatusCode/100 != 2 {
		return nil, fmt.Errorf("HTTP %d", resp.StatusCode)
	}
	dec := json.NewDecoder(bytes.NewReader(data))
	dec.UseNumber()
	var out map[string]any
	if err := dec.Decode(&out); err != nil {
		return nil, fmt.Errorf("decode response: %w", err)
	}
	return out, nil
}

// toString renders a decoded JSON value the way the gateway wrote it (json.Number keeps the digits).
func toString(v any) string {
	switch x := v.(type) {
	case nil:
		return ""
	case string:
		return x
	case json.Number:
		return x.String()
	case bool:
		return strconv.FormatBool(x)
	default:
		b, _ := json.Marshal(x)
		return string(b)
	}
}
