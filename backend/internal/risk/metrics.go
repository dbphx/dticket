package risk

import "github.com/dticket/backend/internal/platform/metrics"

func init() {
	metrics.CounterFunc("dticket_risk_eval_dropped_total",
		"Risk evaluations dropped because MaxInFlight evaluations were already running.",
		func() float64 { return float64(EvalDropped.Load()) })
}
