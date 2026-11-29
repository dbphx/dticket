package inventory

import "github.com/dticket/backend/internal/platform/metrics"

func init() {
	metrics.CounterFunc("dticket_inventory_check_violations_total",
		"Inventory invariant violations found by a check (07 §1); should stay 0.",
		func() float64 { return float64(CheckViolations.Load()) })
}
