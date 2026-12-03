package core

import (
	"math"
	"math/rand"
	"sort"
	"testing"

	"github.com/stretchr/testify/require"
)

// GO-API-124 F2 (stress R2): a stepper / valve-1 simulation. The controller calls numbers every second
// (PlanRatio, ComputeStep with the door as backlog), called buyers come to redeem, valve 1 admits rate × brake per second
// (token bucket), a refused buyer retries after RetryAfterMs. The stress run measured 16–20 refusals (429
// WR_BUSY) per admission and called → admitted p95 60 s, because the stepper called up to 5× what valve 1
// admits and the backlog was ≈ 0 by construction (retry always 500 ms).

type simResult struct {
	admitted, refused int
	waitP95Ms         float64
	maxDoor           int
}

func simulate(t *testing.T, rate, brake, showUp float64, seconds int) simResult {
	t.Helper()
	rng := rand.New(rand.NewSource(7))
	const tickMs = 100
	effRate := rate * brake
	burst := rate
	type buyer struct {
		calledAt, nextTry, refusedAt int64
		tried, refused               bool
	}
	stats := map[int64]*Window{} // per second
	statAt := func(sec int64) *Window {
		w := stats[sec]
		if w == nil {
			w = &Window{}
			stats[sec] = w
		}
		return w
	}
	sum := func(from, to int64) Window {
		var s Window
		for sec := from; sec <= to; sec++ {
			if w := stats[sec]; w != nil {
				s.Called += w.Called
				s.Redeems += w.Redeems
				s.Arrivals += w.Arrivals
			}
		}
		return s
	}
	var queue []*buyer // called buyers who will come (or came) and are not admitted
	door := func(now int64) float64 {
		n := 0
		for _, b := range queue {
			if b.refused && now-b.refusedAt <= DoorLiveMs {
				n++
			}
		}
		return float64(n)
	}
	tokens, issued, serving := burst, 1e6, 0.0
	var res simResult
	var waits []float64
	for now := int64(0); now < int64(seconds)*1000; now += tickMs {
		sec := now / 1000
		tokens = math.Min(burst, tokens+effRate*tickMs/1000)
		if now%1000 == 0 { // controller tick
			ratio := PlanRatio(sum(sec-120, sec-20), float64(sec))
			backlog := door(now)
			step := ComputeStep(StepInput{Rate: rate, BrakeFactor: brake, RedeemRatio: ratio, Backlog: backlog,
				Active: 0, MaxActive: 1e9, Issued: issued, Serving: serving})
			serving += float64(step)
			statAt(sec).Called += float64(step)
			for range step {
				if rng.Float64() < showUp {
					// the page sees CALLED on its next status poll (0–2 s)
					queue = append(queue, &buyer{calledAt: now, nextTry: now + int64(rng.Intn(2000))})
				}
			}
		}
		kept := queue[:0]
		for _, b := range queue {
			if b.nextTry > now {
				kept = append(kept, b)
				continue
			}
			if !b.tried {
				b.tried = true
				statAt(sec).Arrivals++
			}
			if tokens >= 1 {
				tokens--
				statAt(sec).Redeems++
				if sec >= 60 {
					res.admitted++
					waits = append(waits, float64(now-b.calledAt))
				}
				continue
			}
			if sec >= 60 {
				res.refused++
			}
			// redeem.lua's door: refused buyers who retried in the last DoorLiveMs; the hint is its size / effRate
			b.refused, b.refusedAt = true, now
			b.nextTry = now + int64(RetryAfterMs(door(now), effRate, rng.Float64))
			kept = append(kept, b)
		}
		queue = kept
		res.maxDoor = max(res.maxDoor, int(door(now)))
	}
	sort.Float64s(waits)
	if len(waits) > 0 {
		res.waitP95Ms = waits[int(math.Ceil(0.95*float64(len(waits))))-1]
	}
	return res
}

func TestPlanCallsWhatValveOneAdmits(t *testing.T) {
	for _, c := range []struct {
		name                string
		rate, brake, showUp float64
	}{
		{"rate 100, brake 1, all come", 100, 1, 1},
		{"rate 100, brake 0.2 (stress A3), all come", 100, 0.2, 1},
		{"rate 50, brake 1, 70 % come", 50, 1, 0.7},
	} {
		t.Run(c.name, func(t *testing.T) {
			r := simulate(t, c.rate, c.brake, c.showUp, 300)
			ratio := float64(r.refused) / float64(r.admitted)
			t.Logf("admitted %d refused %d (%.2f : 1) wait p95 %.1f s max door %d", r.admitted, r.refused, ratio, r.waitP95Ms/1000, r.maxDoor)
			effRate := c.rate * c.brake
			require.Greater(t, float64(r.admitted), 0.8*effRate*240, "valve 1 stays busy: the stepper calls enough")
			require.Less(t, ratio, 2.0, "refusals per admission bounded (stress: 16–20 : 1)")
			require.Less(t, r.waitP95Ms, 20_000.0, "called → admitted p95 bounded (stress: 60 s)")
		})
	}
}
