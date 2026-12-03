package core

import "math"

type StepInput struct {
	Rate, BrakeFactor, RedeemRatio, Backlog float64
	Active, MaxActive, Issued, Serving      float64
}

// DoorSeconds: the stepper stops calling while more than this many seconds of valve-1 admissions wait at the
// door (Backlog: the live members of redeem.lua's door ZSET, Counters.Door). It also bounds the retry hint (RetryAfterMs, backlog / effRate).
const DoorSeconds = 5

// ComputeStep: spec 06 §6.3. RedeemRatio must already be clamped.
func ComputeStep(i StepInput) int {
	effRate := i.Rate * i.BrakeFactor
	if !(effRate > 0) {
		return 0
	}
	// GO-API-124 F2: at most DoorSeconds of admissions waiting at the door (was 10 s, unreachable with the old
	// backlog): more would only wait in 429 retries
	if i.Backlog > effRate*DoorSeconds {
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
