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
	metrics.LabeledCounterFunc("dticket_payment_unconfirmed_total",
		"PAYMENT_UNCONFIRMED incidents opened, per provider: attempts with no gateway result well after their hold expired.", "provider",
		func(emit func(string, float64)) {
			PaymentUnconfirmed.Range(func(label string, n int64) { emit(label, float64(n)) })
		})
	metrics.LabeledCounterFunc("dticket_payment_gateway_errors_total",
		"Gateway calls of the payment workers that failed (unreachable, error answer, bad response), per provider.op.", "op",
		func(emit func(string, float64)) {
			GatewayErrors.Range(func(label string, n int64) { emit(label, float64(n)) })
		})
	metrics.LabeledCounterFunc("dticket_payment_job_handbacks_total",
		"payment.query / refund.execute jobs handed back by a commerce process that lacks the gateway, per provider.op.", "op",
		func(emit func(string, float64)) {
			JobHandbacks.Range(func(label string, n int64) { emit(label, float64(n)) })
		})
}

// JobHandbacks (gateway_health.go) is dticket_payment_job_handbacks_total{op}.

// GatewayErrors is dticket_payment_gateway_errors_total{op}: failed gateway calls of the workers, labelled
// "<PROVIDER>.<query|refund|query_refund>".
var GatewayErrors CounterVec
