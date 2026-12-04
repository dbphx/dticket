package payments

// The gateway records of the audit log (platform/auditlog, kind "gateway"; GO-API-131 phase 2): one per
// outbound call to a gateway (create, query, refund, refund_query) and one per inbound callback (ipn, return).
// Every function here only builds a record in memory and queues it (auditlog.Emit never blocks, never fails):
// nothing is added to the transaction or to the gateway call it describes. Secrets and signatures are removed
// by the encoder (platform/pii) whatever a map holds; URLs lose their whole query here, because a gateway's
// pay URL carries opaque tokens under names no rule knows (MoMo's t and s).

import (
	"context"
	"errors"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"time"

	"github.com/dticket/backend/internal/platform/auditlog"
)

// gwStatusError is the status of a gateway call that returned an error instead of an answer.
const gwStatusError = "ERROR"

// auditParams is a copy of a gateway parameter map for a record: card numbers masked (redactParam), a URL
// reduced to scheme, host and path.
func auditParams(m map[string]string) map[string]string {
	if len(m) == 0 {
		return nil
	}
	out := make(map[string]string, len(m))
	for k, v := range m {
		out[k] = bareURL(redactParam(k, v))
	}
	return out
}

// bareURL cuts the query and fragment of an http(s) URL; any other value is returned as it is.
func bareURL(v string) string {
	if !strings.HasPrefix(v, "http://") && !strings.HasPrefix(v, "https://") {
		return v
	}
	if i := strings.IndexAny(v, "?#"); i >= 0 {
		return v[:i]
	}
	return v
}

func attemptRequest(a Attempt) map[string]string {
	m := map[string]string{"ref": a.ProviderRef, "amount": strconv.FormatInt(a.Amount, 10), "method": a.Method, "orderCode": a.OrderCode}
	if a.ProviderRequestID != "" {
		m["requestId"] = a.ProviderRequestID
	}
	return m
}

// signatureOf: false when err says the answer's signature did not verify, true for an answer, nil when the
// call failed before any signature could be checked.
func signatureOf(err error) *bool {
	switch {
	case err == nil:
		v := true
		return &v
	case errors.Is(err, ErrBadSignature):
		v := false
		return &v
	}
	return nil
}

func gatewayErrorCode(err error) string {
	var ge *GatewayError
	if errors.As(err, &ge) {
		return ge.Code
	}
	return ""
}

// auditedCreate is p.CreatePayment with its gateway record.
func auditedCreate(ctx context.Context, p Provider, a Attempt) (string, error) {
	start := time.Now()
	payURL, err := p.CreatePayment(ctx, a)
	if auditlog.Enabled() {
		rec := auditlog.Record{Kind: auditlog.KindGateway, At: start, Duration: time.Since(start), Provider: string(a.Provider), Operation: "create",
			ProviderRef: a.ProviderRef, AttemptID: a.ID, OrderID: a.OrderID, Status: string(OutcomeSuccess), Request: attemptRequest(a)}
		if err != nil {
			rec.Status, rec.ResultCode = gwStatusError, gatewayErrorCode(err)
			rec.Response = map[string]string{"error": truncate(err.Error(), 300)}
		} else {
			rec.Response = map[string]string{"payUrl": bareURL(payURL)}
		}
		auditlog.Emit(ctx, rec)
	}
	return payURL, err
}

// auditedQuery is p.Query with its gateway record.
func auditedQuery(ctx context.Context, p Provider, a Attempt) (VerifiedResult, error) {
	start := time.Now()
	res, err := p.Query(ctx, a)
	if auditlog.Enabled() {
		rec := auditlog.Record{Kind: auditlog.KindGateway, At: start, Duration: time.Since(start), Provider: string(a.Provider), Operation: "query",
			ProviderRef: a.ProviderRef, AttemptID: a.ID, OrderID: a.OrderID, Request: attemptRequest(a), SignatureValid: signatureOf(err)}
		if err != nil {
			rec.Status, rec.ResultCode = gwStatusError, gatewayErrorCode(err)
			rec.Response = map[string]string{"error": truncate(err.Error(), 300)}
		} else {
			rec.Status, rec.ResultCode, rec.ProviderTxnID = string(res.Outcome), res.ResultCode, res.ProviderTxnID
			rec.Response = auditParams(res.Raw)
			if rec.Response == nil && res.Message != "" {
				rec.Response = map[string]string{"message": res.Message}
			}
		}
		auditlog.Emit(ctx, rec)
	}
	return res, err
}

// auditedRefund is p.Refund (op "refund") or p.QueryRefund (op "refund_query") with its gateway record.
func auditedRefund(ctx context.Context, op string, call func(context.Context, RefundReq) (RefundResult, error), rq RefundReq) (RefundResult, error) {
	start := time.Now()
	res, err := call(ctx, rq)
	if auditlog.Enabled() {
		a := rq.Attempt
		req := map[string]string{"ref": a.ProviderRef, "refundRef": rq.RefundRef, "refundId": rq.RefundID, "amount": strconv.FormatInt(rq.Amount, 10),
			"full": strconv.FormatBool(rq.Full), "reason": rq.Reason, "txnId": a.ProviderTxnID}
		rec := auditlog.Record{Kind: auditlog.KindGateway, At: start, Duration: time.Since(start), Provider: string(a.Provider), Operation: op,
			ProviderRef: a.ProviderRef, ProviderTxnID: a.ProviderTxnID, AttemptID: a.ID, OrderID: a.OrderID, Request: req,
			SignatureValid: signatureOf(err)}
		if err != nil {
			rec.Status, rec.ResultCode = gwStatusError, gatewayErrorCode(err)
			rec.Response = map[string]string{"error": truncate(err.Error(), 300)}
		} else {
			rec.Status, rec.ResultCode = string(res.Status), res.ResultCode
			rec.Response = auditParams(res.Raw)
			if rec.Response == nil {
				rec.Response = map[string]string{}
			}
			if res.ProviderRefundTxnID != "" {
				rec.Response["refundTxnId"] = res.ProviderRefundTxnID
			}
			if res.Message != "" && rec.Response["message"] == "" {
				rec.Response["message"] = res.Message
			}
		}
		auditlog.Emit(ctx, rec)
	}
	return res, err
}

// auditCallback emits the gateway record of an inbound callback (op "ipn" or "return") once its answer is
// decided: the parameters received (signatures removed by the encoder), whether the signature verified, the
// outcome written to payment_callback_log, and the status answered. The order and the attempt are the ones
// Apply found for the reference (auditlog.With in apply), when it ran.
func auditCallback(ctx context.Context, p Method, op string, q url.Values, res VerifiedResult, sigValid bool, outcome string, status int, start time.Time) {
	if !auditlog.Enabled() {
		return
	}
	ref := res.ProviderRef
	if ref == "" {
		ref = trimRef(q.Get(refParams[p]))
	}
	valid := sigValid
	auditlog.Emit(ctx, auditlog.Record{Kind: auditlog.KindGateway, At: start, Duration: time.Since(start), Provider: string(p), Operation: op,
		ProviderRef: ref, ProviderTxnID: res.ProviderTxnID, ResultCode: res.ResultCode, Status: outcome, SignatureValid: &valid,
		Request: auditParams(flatten(q)), Response: map[string]string{"httpStatus": strconv.Itoa(status), "outcome": string(res.Outcome)}})
}

// statusOr is the status a handler answered (0 = it wrote none: 200).
func statusOr(status int) int {
	if status == 0 {
		return http.StatusOK
	}
	return status
}
