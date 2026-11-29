package ratelimit

import "github.com/dticket/backend/internal/platform/metrics"

func init() {
	metrics.CounterFunc("dticket_ratelimit_fail_open_total",
		"Requests let through because the rate limiter could not answer (Redis error or timeout).",
		func() float64 { return float64(FailOpen.Load()) })
}
