package core

import "math"

type Health struct {
	HoldP95Ms, PgCpu, Api5xxPct float64
	Ts                          int64
}

type BrakeState struct {
	Factor       float64
	LastChangeMs int64
	ZeroSinceMs  *int64
	// OkSinceMs is the start of the current continuous run of api5xxPct < 1; nil if not in one.
	OkSinceMs *int64
}

const (
	staleMs        = 30_000
	recoverEveryMs = 30_000
	zeroRestartMs  = 60_000
)

func round3(n float64) float64 { return math.Floor(n*1000+0.5) / 1000 }

// NextBrake: spec 06 §6.4. Call once per 5s evaluation.
func NextBrake(prev BrakeState, h *Health, nowMs int64) BrakeState {
	if h == nil || nowMs-h.Ts > staleMs {
		return prev
	}
	var okSince *int64
	if h.Api5xxPct < 1 {
		if prev.OkSinceMs != nil {
			okSince = prev.OkSinceMs
		} else {
			v := nowMs
			okSince = &v
		}
	}
	if h.Api5xxPct > 2 {
		last := nowMs
		if prev.Factor == 0 {
			last = prev.LastChangeMs
		}
		zero := prev.ZeroSinceMs
		if zero == nil {
			v := nowMs
			zero = &v
		}
		return BrakeState{Factor: 0, LastChangeMs: last, ZeroSinceMs: zero, OkSinceMs: okSince}
	}
	if prev.Factor == 0 {
		if okSince != nil && nowMs-*okSince >= zeroRestartMs {
			return BrakeState{Factor: 0.2, LastChangeMs: nowMs, OkSinceMs: okSince}
		}
		n := prev
		n.OkSinceMs = okSince
		return n
	}
	n := prev
	n.OkSinceMs = okSince
	if h.HoldP95Ms > 500 || h.PgCpu > 75 {
		n.Factor = math.Max(0.2, round3(prev.Factor*0.7))
		n.LastChangeMs = nowMs
		return n
	}
	if nowMs-prev.LastChangeMs >= recoverEveryMs && prev.Factor < 1 {
		n.Factor = math.Min(1, round3(prev.Factor+0.1))
		n.LastChangeMs = nowMs
	}
	return n
}
