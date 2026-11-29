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
}
