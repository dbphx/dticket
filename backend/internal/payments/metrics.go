package payments

import "github.com/dticket/backend/internal/platform/metrics"

func init() {
	metrics.CounterFunc("dticket_ipn_signature_invalid_total",
		"Payment gateway callbacks (IPN / return) refused for their signature.",
		func() float64 { return float64(IPNSignatureInvalid.Load()) })
	metrics.LabeledCounterFunc("dticket_reconcile_violations_total",
		"Rows returned by a reconciliation or inventory invariant check, per check; should stay 0.", "check",
		func(emit func(string, float64)) {
			ReconcileViolations.Range(func(label string, n int64) { emit(label, float64(n)) })
		})
	metrics.CounterFunc("dticket_payment_unconfirmed_total",
		"PAYMENT_UNCONFIRMED incidents opened: attempts with no gateway result well after their hold expired (alert P1).",
		func() float64 { return float64(PaymentUnconfirmed.Load()) })
	metrics.LabeledCounterFunc("dticket_payment_gateway_errors_total",
		"Gateway calls of the payment workers that failed (unreachable, error answer, bad response), per provider.op.", "op",
		func(emit func(string, float64)) {
			GatewayErrors.Range(func(label string, n int64) { emit(label, float64(n)) })
		})
}

// GatewayErrors is dticket_payment_gateway_errors_total{op}: failed gateway calls of the workers, labelled
// "<PROVIDER>.<query|refund|query_refund>".
var GatewayErrors CounterVec
