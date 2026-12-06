// Package payments is the payment side of checkout (spec 02 §4, §6, §8; 07 §3.2–§3.4, §7): gateway adapters
// (VNPay, MoMo, and a mock for dev/test), payment attempts, the exactly-once Apply of a payment result, the
// IPN / return handlers, and the payment.query and refund.execute workers.
//
// Money correctness rules every path here keeps:
//   - Apply is the only writer of a payment result. It locks event → show → orders → payment_attempt (07 §5),
//     a SUCCEEDED attempt is final, and order.paid is written only by the conditional PENDING_PAYMENT|EXPIRED
//     → PAID transition: one PAID per order, whatever the number of IPNs, queries and returns.
//   - Money that cannot become a ticket (late without seats, cancelled order, duplicate attempt, sale
//     cancelled) always gets a system refund row in the same tx (never "money without ticket", M3).
//   - Gateway calls never run inside a transaction and are bounded by gatewayTimeout (≤ 10 s, the
//     idempotency lease is 30 s).
package payments

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"sort"
	"strings"
	"time"
)

// Method is a payment method the buyer picks (payment_method_config.method); here one per provider.
type Method string

const (
	MethodMock  Method = "MOCK"
	MethodVNPay Method = "VNPAY"
	MethodMoMo  Method = "MOMO"
)

// Outcome is a gateway's verdict on a payment (02 §4.1).
type Outcome string

const (
	OutcomeSuccess Outcome = "SUCCESS"
	OutcomeFailed  Outcome = "FAILED"
	OutcomePending Outcome = "PENDING"
)

// Sources of a VerifiedResult.
const (
	SourceIPN            = "IPN"
	SourceReturn         = "RETURN"
	SourceQuery          = "QUERY"
	SourceReconciliation = "RECONCILIATION"
)

// VerifiedResult is a payment result whose signature (or TLS origin, for a query) has been checked.
// Amount is in VND (VNPay's ×100 already divided).
type VerifiedResult struct {
	Provider         Method
	ProviderRef      string
	ProviderTxnID    string
	Outcome          Outcome
	Amount           int64
	ResultCode       string
	Message          string
	PayerFingerprint string // bank code / card type / wallet pay type when the gateway reports it
	Source           string // IPN | RETURN | QUERY | RECONCILIATION
	Raw              map[string]string
}

// ApplyOutcome is what Apply did with a result.
type ApplyOutcome string

const (
	Applied        ApplyOutcome = "APPLIED"         // PENDING_PAYMENT → PAID
	Duplicate      ApplyOutcome = "DUPLICATE"       // already final / pending / repeated failure: nothing changed
	NotFound       ApplyOutcome = "NOT_FOUND"       // no attempt with this provider reference
	Failed         ApplyOutcome = "FAILED"          // attempt → FAILED (maybe the order → CANCELLED after 5)
	Late           ApplyOutcome = "LATE"            // EXPIRED → PAID through Reacquire
	Refunded       ApplyOutcome = "REFUNDED"        // paid money that cannot be a ticket: automatic refund
	AmountMismatch ApplyOutcome = "AMOUNT_MISMATCH" // attempt AMOUNT_MISMATCH, incident, refund awaiting approval
)

// ErrBadSignature: the callback's signature (or merchant code) does not verify. Never processed further.
var ErrBadSignature = errors.New("payments: invalid signature")

// GatewayError: the gateway's merchant API answered an error without signing it (e.g. VNPay sandbox's
// `{"vnp_ResponseCode":"99","vnp_Message":"Unexpected error"}`). It is a gateway-side failure, retried like a
// timeout; it is not ErrBadSignature (nothing forged) and its content never decides anything.
type GatewayError struct {
	Provider      Method
	Op            string // querydr, refund, query, …
	Code, Message string
}

func (e *GatewayError) Error() string {
	return fmt.Sprintf("%s %s: gateway error %s %q (unsigned)", strings.ToLower(string(e.Provider)), e.Op, e.Code, e.Message)
}

// knownProvider: this code base has an adapter for m (MOCK, VNPAY, MOMO). A process may still run without
// one of them (PAYMENT_METHODS); another payment_provider value (ZALOPAY, …) has no adapter anywhere.
func knownProvider(m Method) bool { return m == MethodMock || m == MethodVNPay || m == MethodMoMo }

// missingGatewayRetry: a worker whose process lacks a known gateway reschedules that gateway's job after this
// (one WARN per job and run), so a worker that has it takes the job (sandbox report B5: a k8s commerce without
// VNPAY sharing the database finalized VNPay refunds as MANUAL_REQUIRED).
const missingGatewayRetry = time.Minute

// errGatewayNotHere: the attempt's gateway is known but not enabled in this process.
type errGatewayNotHere struct{ provider Method }

func (e errGatewayNotHere) Error() string {
	return "payments: gateway " + string(e.provider) + " is not enabled in this process"
}

// gatewayTimeout bounds every gateway HTTP call: keyed handlers must finish well within the 30 s
// idempotency lease.
const gatewayTimeout = 10 * time.Second

func newHTTPClient() *http.Client { return &http.Client{Timeout: gatewayTimeout} }

// Attempt is the payment_attempt row as the adapters need it.
type Attempt struct {
	ID, OrderID, OrderCode string
	Seq                    int
	Provider               Method
	Method                 string
	ProviderRef            string
	ProviderRequestID      string
	ProviderTxnID          string
	Amount                 int64
	PaymentFee             int64
	Status                 string
	ProviderCreatedAt      time.Time
	ExpiresAt              time.Time
	ClientIP               string
	PayURL                 string
	// ResultSource is payment_attempt.result_source: set once a final gateway result was recorded ("" = none).
	ResultSource string
	// HandedBack: payment_attempt.handback_since is set (a worker without the gateway handed its job back).
	HandedBack bool
	// ReturnBase (not stored) is the origin the buyer's browser comes back to from the gateway (return URL,
	// mock pay page): the allowed origin the buyer started the payment on (Module.WithReturnOrigins), "" =
	// the adapter's PublicBaseURL. Server-to-server URLs (IPN) never use it.
	ReturnBase string
}

// returnBase is a.ReturnBase, else the adapter's public base, without a trailing '/'.
func returnBase(a Attempt, public string) string {
	if a.ReturnBase != "" {
		return strings.TrimRight(a.ReturnBase, "/")
	}
	return strings.TrimRight(public, "/")
}

// awaitsResult: the gateway may still report a result we lack — CREATED / PENDING, or EXPIRED (the hold ran
// out first) with no final gateway result recorded. The payment.query chain, the reconciliation sweep and the
// return URL keep asking about such an attempt: a payment completed after the hold expired whose IPN was lost
// still reaches Apply (late path, 02 §4.4).
func (a Attempt) awaitsResult() bool {
	return a.Status == attemptCreated || a.Status == attemptPending || (a.Status == attemptExpired && a.ResultSource == "")
}

// notPaidPending lists, per gateway, the pending result codes that mean the buyer paid nothing (not found,
// waiting for the buyer); each set sits next to its gateway's outcome mapping. R2 exempts an EXPIRED attempt
// whose gateway answered pending after its expiry only with one of these codes: any other pending code
// (money debited or in flight, or unknown) keeps being reported after 72 h.
var notPaidPending = map[Method][]string{MethodVNPay: vnpNotPaidCodes, MethodMoMo: momoNotPaidCodes, MethodMock: mockNotPaidCodes}

// notPaidPendingKeys is notPaidPending as "PROVIDER:code" (payment_attempt.provider || ':' || pending_code).
func notPaidPendingKeys() []string {
	var out []string
	for m, codes := range notPaidPending {
		for _, c := range codes {
			out = append(out, string(m)+":"+c)
		}
	}
	sort.Strings(out)
	return out
}

// RefundReq is one refund call. RefundRef is refund.provider_refund_ref (generated once, sent as the
// gateway's request id); RefundID is refund.id.
type RefundReq struct {
	RefundID, RefundRef string
	Attempt             Attempt
	Amount              int64
	Full                bool
	Reason, CreatedBy   string
}

// RefundStatus is a gateway's verdict on a refund.
type RefundStatus string

const (
	RefundSucceeded  RefundStatus = "SUCCEEDED"
	RefundProcessing RefundStatus = "PROCESSING"
	RefundFailed     RefundStatus = "FAILED"
	RefundNotFound   RefundStatus = "NOT_FOUND" // QueryRefund: the gateway has no such refund (safe to call Refund)
)

// RefundResult: Permanent with FAILED means retrying is pointless (MANUAL_REQUIRED, 02 §6.3).
type RefundResult struct {
	Status              RefundStatus
	Permanent           bool
	ProviderRefundTxnID string
	ResultCode, Message string
	Raw                 map[string]string
}

// Provider is one gateway adapter (02 §8.1).
type Provider interface {
	Method() Method
	// CreatePayment returns the URL the buyer is sent to (VNPay signs a URL; MoMo calls its create API).
	CreatePayment(ctx context.Context, a Attempt) (payURL string, err error)
	// VerifyCallback checks an IPN / return parameter set (query string, form, or a flattened JSON body) and
	// parses it. ErrBadSignature when the signature or merchant code is wrong.
	VerifyCallback(q url.Values) (VerifiedResult, error)
	// IPNResponse is the answer the gateway expects for an IPN (02 §4.2 table).
	IPNResponse(res ApplyOutcome, err error) (status int, body []byte)
	// Query asks the gateway for the attempt's result (a gateway that does not know it yet → PENDING).
	Query(ctx context.Context, a Attempt) (VerifiedResult, error)
	Refund(ctx context.Context, r RefundReq) (RefundResult, error)
	QueryRefund(ctx context.Context, r RefundReq) (RefundResult, error)
}

// vnZone is Asia/Ho_Chi_Minh (no DST): VNPay dates and the business day.
var vnZone = time.FixedZone("ICT", 7*3600)
