package core

import "math"

type Health struct {
	HoldP95Ms, PgCpu, Api5xxPct float64
	Ts                          int64
	// Down: the api itself stopped answering (no pod heartbeat for DeadAfter, apihealth). A global failure, not
	// a burst: the brake stops serving at once.
	Down bool
}

type BrakeState struct {
	Factor       float64
	LastChangeMs int64
	ZeroSinceMs  *int64
	// OkSinceMs is the start of the current continuous run of api5xxPct < okPct; nil if not in one.
	OkSinceMs *int64
	// SevereSinceMs is the start of the current continuous run of api5xxPct ≥ SeverePct; nil if not in one.
	SevereSinceMs *int64
}

const (
	staleMs        = 30_000
	recoverEveryMs = 30_000
	zeroRestartMs  = 60_000
	// TripPct: an order-route 5xx rate at or above this (over the reader's minimum sample) is a hot signal,
	// like a slow hold p95 or a hot PG: one ×0.7 step per evaluation, floor 0.2 (GO-API-124 F1; was "> 2 % → 0").
	TripPct = 20
	// SeverePct held for SevereForMs: checkout is really failing, the brake stops (0).
	SeverePct   = 50
	SevereForMs = 20_000
	// okPct: the clean run that restarts a stopped queue (0 → 0.2 after zeroRestartMs).
	okPct = 5
	// floorFactor: the gradual brake never goes below this on its own.
	floorFactor = 0.2
)

func round3(n float64) float64 { return math.Floor(n*1000+0.5) / 1000 }

// NextBrake: spec 06 §6.4, as amended by GO-API-124 F1. Call once per 5 s evaluation.
//
//   - Down (no api heartbeat) → 0 at once.
//   - api5xx ≥ SeverePct continuously for SevereForMs → 0.
//   - api5xx ≥ TripPct, hold p95 > 500 ms or PG CPU > 75 % → ×0.7 per evaluation, floor 0.2.
//   - otherwise +0.1 every 30 s up to 1; from 0, after zeroRestartMs of api5xx < okPct → 0.2.
func NextBrake(prev BrakeState, h *Health, nowMs int64) BrakeState {
	if h == nil || nowMs-h.Ts > staleMs {
		return prev
	}
	since := func(cond bool, cur *int64) *int64 {
		if !cond {
			return nil
		}
		if cur != nil {
			return cur
		}
		v := nowMs
		return &v
	}
	okSince := since(!h.Down && h.Api5xxPct < okPct, prev.OkSinceMs)
	severeSince := since(h.Down || h.Api5xxPct >= SeverePct, prev.SevereSinceMs)
	if h.Down || (severeSince != nil && nowMs-*severeSince >= SevereForMs) {
		last := nowMs
		if prev.Factor == 0 {
			last = prev.LastChangeMs
		}
		zero := prev.ZeroSinceMs
		if zero == nil {
			v := nowMs
			zero = &v
		}
		return BrakeState{Factor: 0, LastChangeMs: last, ZeroSinceMs: zero, OkSinceMs: okSince, SevereSinceMs: severeSince}
	}
	n := prev
	n.OkSinceMs, n.SevereSinceMs = okSince, severeSince
	if prev.Factor == 0 {
		if okSince != nil && nowMs-*okSince >= zeroRestartMs {
			return BrakeState{Factor: floorFactor, LastChangeMs: nowMs, OkSinceMs: okSince}
		}
		return n
	}
	if h.Api5xxPct >= TripPct || h.HoldP95Ms > 500 || h.PgCpu > 75 {
		n.Factor = math.Max(floorFactor, round3(prev.Factor*0.7))
		n.LastChangeMs = nowMs
		return n
	}
	if nowMs-prev.LastChangeMs >= recoverEveryMs && prev.Factor < 1 {
		n.Factor = math.Min(1, round3(prev.Factor+0.1))
		n.LastChangeMs = nowMs
	}
	return n
}
