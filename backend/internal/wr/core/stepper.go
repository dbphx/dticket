package core

import "math"

type StepInput struct {
	Rate, BrakeFactor, RedeemRatio, Backlog float64
	Active, MaxActive, Issued, Serving      float64
}

// ComputeStep: spec 06 §6.3. RedeemRatio must already be clamped.
func ComputeStep(i StepInput) int {
	effRate := i.Rate * i.BrakeFactor
	if !(effRate > 0) {
		return 0
	}
	if i.Backlog > effRate*10 {
		return 0
	}
	if i.Active >= i.MaxActive*0.9 {
		return 0
	}
	step := math.Ceil(effRate / i.RedeemRatio)
	return int(math.Max(0, math.Min(step, i.Issued-i.Serving)))
}

// ComputeRedeemRatio: 0.8 for the first 60s after open (or with no samples), else redeems/called in [0.2, 1].
func ComputeRedeemRatio(redeems, called, sinceOpenSec float64) float64 {
	if sinceOpenSec < 60 || called == 0 {
		return 0.8
	}
	return math.Min(1, math.Max(0.2, redeems/called))
}

// ComputeBacklog: called60*ratio - redeems60, floored at 0.
func ComputeBacklog(called60, redeems60, ratio float64) float64 {
	return math.Max(0, called60*ratio-redeems60)
}
