package core

// Window is one stats window (sums of stats:{sec}): numbers called, admissions reserved (redeems) and called
// numbers that tried to redeem for the first time (arrivals, bumped once per number by redeem.lua step 9).
type Window struct{ Called, Redeems, Arrivals float64 }

// PlanRatio is the share of called numbers that come to redeem (spec 06 §6.3 redeemRatio), from the ratio
// window [t−120 s, t−20 s]: arrivals / called, clamped [0.2, 1]; 0.8 in the first 60 s or without samples.
//
// GO-API-124 F2: it was redeems / called. Redeems are capped by valve 1, so when valve 1 throttled, the ratio
// fell, the stepper called up to 5× what valve 1 admits, and the 429s fed the fall (stress R2). Arrivals
// count a buyer who came, admitted or not. A window without arrivals but with redeems (a redeem.lua from
// before this change still running) falls back to redeems.
func PlanRatio(w120 Window, sinceOpenSec float64) float64 {
	came := w120.Arrivals
	if came == 0 {
		came = w120.Redeems
	}
	return ComputeRedeemRatio(came, w120.Called, sinceOpenSec)
}

// DoorLiveMs: a buyer refused by valve 1 counts at the door (redeem.lua's door ZSET, scored by the last
// refusal) while it retried within this long. The retry hint is at most 5 s ± 30 %, so every live waiter
// retries well inside it; one who left drops out after it.
const DoorLiveMs = 10_000

// LineLiveMs (GO-API-142): how long a called buyer holds its place in line for the checkout (redeem.lua step
// 10a, spec 06 §7.3). A number that has not tried yet holds it for this long after being called (activeClock:
// the page sees the call on its next status poll, 3 s ± 10 %, then redeems); one refused at the door holds it
// while it retried within this long (the CHECKOUT_FULL / QUEUE_AHEAD hint is at most 10 s). After that a higher
// called number may take the place; the late one keeps its redeem window and waits for the next free place.
const LineLiveMs = 15_000
