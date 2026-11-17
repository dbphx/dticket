package core

import "math"

// RetryAfterMs: spec 06 §7.3, clamp(1000*backlog/max(effRate,1), 500, 5000) then jitter +-30%.
// rand returns [0,1). Rounds half up like JS Math.round.
func RetryAfterMs(backlog, effRate float64, rand func() float64) int {
	base := math.Min(5000, math.Max(500, (1000*backlog)/math.Max(effRate, 1)))
	return int(math.Floor(base*(1+(rand()*2-1)*0.3) + 0.5))
}
