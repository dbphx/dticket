package core

import (
	"testing"

	"github.com/stretchr/testify/require"
)

const T int64 = 1_000_000

func st(f func(*BrakeState)) BrakeState {
	s := BrakeState{Factor: 1, LastChangeMs: T - 100_000}
	if f != nil {
		f(&s)
	}
	return s
}

func hl(ts int64, f func(*Health)) *Health {
	h := &Health{HoldP95Ms: 100, PgCpu: 40, Api5xxPct: 0, Ts: ts}
	if f != nil {
		f(h)
	}
	return h
}

func i64(v int64) *int64 { return &v }

func TestBrakeApiDownStopsAtOnce(t *testing.T) {
	// the api itself is silent (no pod heartbeat): a global failure, not a burst — 0 at once
	n := NextBrake(st(nil), hl(T, func(h *Health) { h.Api5xxPct = 100; h.Down = true }), T)
	require.Equal(t, 0.0, n.Factor)
	require.Equal(t, i64(T), n.ZeroSinceMs)
	require.Equal(t, T, n.LastChangeMs)
}

func TestBrakeErrorRateBelowTripHolds(t *testing.T) {
	// 19 % 5xx is under the trip rate: no slow-down (the old rule went to 0 above 2 %)
	n := NextBrake(st(nil), hl(T, func(h *Health) { h.Api5xxPct = 19 }), T)
	require.Equal(t, 1.0, n.Factor)
}

func TestBrakeErrorRateSlowsDownGraduallyWithFloor(t *testing.T) {
	s := st(nil)
	hot := func(ts int64) *Health { return hl(ts, func(h *Health) { h.Api5xxPct = 30 }) }
	var seen []float64
	for i := int64(0); i < 20; i++ {
		s = NextBrake(s, hot(T+i*5000), T+i*5000)
		seen = append(seen, s.Factor)
	}
	require.InDelta(t, 0.7, seen[0], 1e-9, "one evaluation over the trip rate: one ×0.7 step, never straight to 0")
	for _, f := range seen {
		require.GreaterOrEqual(t, f, 0.2, "a sustained 30 %% error rate never stops the queue: floor 0.2")
	}
	require.Equal(t, 0.2, seen[len(seen)-1])
}

func TestBrakeTransientBurstRecoversGradually(t *testing.T) {
	s := st(nil)
	s = NextBrake(s, hl(T, func(h *Health) { h.Api5xxPct = 40 }), T)
	require.InDelta(t, 0.7, s.Factor, 1e-9)
	// clean again: +0.1 every 30 s, back to 1
	for d := int64(5000); d <= 120_000; d += 5000 {
		s = NextBrake(s, hl(T+d, nil), T+d)
		require.Greater(t, s.Factor, 0.0)
	}
	require.Equal(t, 1.0, s.Factor)
}

func TestBrakeSevereSustainedStops(t *testing.T) {
	s := st(nil)
	bad := func(ts int64) *Health { return hl(ts, func(h *Health) { h.Api5xxPct = 60 }) }
	for d := int64(0); d < SevereForMs; d += 5000 {
		s = NextBrake(s, bad(T+d), T+d)
		require.Greater(t, s.Factor, 0.0, "≥ 50 %% for less than SevereForMs: slowed, not stopped")
	}
	s = NextBrake(s, bad(T+SevereForMs), T+SevereForMs)
	require.Equal(t, 0.0, s.Factor)
	// a dip under the severe rate restarts the run
	s2 := st(nil)
	s2 = NextBrake(s2, bad(T), T)
	s2 = NextBrake(s2, hl(T+5000, func(h *Health) { h.Api5xxPct = 30 }), T+5000)
	s2 = NextBrake(s2, bad(T+10_000), T+10_000)
	s2 = NextBrake(s2, bad(T+SevereForMs), T+SevereForMs)
	require.Greater(t, s2.Factor, 0.0)
}

func TestBrakeMultiplies(t *testing.T) {
	f := func(fn func(*Health)) float64 { return NextBrake(st(nil), hl(T, fn), T).Factor }
	require.InDelta(t, 0.7, f(func(h *Health) { h.HoldP95Ms = 501 }), 1e-9)
	require.InDelta(t, 0.7, f(func(h *Health) { h.PgCpu = 76 }), 1e-9)
	require.Equal(t, 0.2, NextBrake(st(func(s *BrakeState) { s.Factor = 0.25 }), hl(T, func(h *Health) { h.PgCpu = 76 }), T).Factor)
	require.Equal(t, 0.2, NextBrake(st(func(s *BrakeState) { s.Factor = 0.2 }), hl(T, func(h *Health) { h.PgCpu = 76 }), T).Factor)
	require.Equal(t, 1.0, f(func(h *Health) { h.HoldP95Ms = 500; h.PgCpu = 75 }))
}

func TestBrakeMultipliesOncePerCall(t *testing.T) {
	s := st(nil)
	hot := func(ts int64) *Health { return hl(ts, func(h *Health) { h.PgCpu = 90 }) }
	s = NextBrake(s, hot(T), T)
	s = NextBrake(s, hot(T+5000), T+5000)
	require.InDelta(t, 0.49, s.Factor, 1e-9)
}

func TestBrakeRecovers(t *testing.T) {
	s := st(func(s *BrakeState) { s.Factor = 0.5; s.LastChangeMs = T })
	at := func(d int64) { s = NextBrake(s, hl(T+d, nil), T+d) }
	at(29_000)
	require.Equal(t, 0.5, s.Factor)
	at(30_000)
	require.InDelta(t, 0.6, s.Factor, 1e-9)
	at(35_000)
	require.InDelta(t, 0.6, s.Factor, 1e-9)
	at(60_000)
	require.InDelta(t, 0.7, s.Factor, 1e-9)
	top := NextBrake(st(func(s *BrakeState) { s.Factor = 0.95; s.LastChangeMs = 0 }), hl(T, nil), T)
	require.Equal(t, 1.0, top.Factor)
}

func TestBrakeZeroRestart(t *testing.T) {
	s := NextBrake(st(nil), hl(T, func(h *Health) { h.Api5xxPct = 100; h.Down = true }), T)
	require.Equal(t, 0.0, s.Factor)
	ok := func(pct float64, ts int64) *Health { return hl(ts, func(h *Health) { h.Api5xxPct = pct }) }
	tt := T + 5000
	s = NextBrake(s, ok(3, tt), tt)
	require.Equal(t, 0.0, s.Factor)
	require.Equal(t, i64(tt), s.OkSinceMs, "under okPct (5 %%) starts the clean run")
	okStart := tt
	for tt += 5000; tt < okStart+zeroRestartMs; tt += 5000 {
		s = NextBrake(s, ok(3, tt), tt)
		require.Equal(t, 0.0, s.Factor)
	}
	s = NextBrake(s, ok(6, tt), tt)
	require.Equal(t, 0.0, s.Factor)
	require.Nil(t, s.OkSinceMs)
	ok2 := tt + 5000
	s = NextBrake(s, ok(0.1, ok2), ok2)
	s = NextBrake(s, ok(0.1, ok2+zeroRestartMs), ok2+zeroRestartMs)
	require.Equal(t, 0.2, s.Factor)
	require.Nil(t, s.ZeroSinceMs)
	require.Equal(t, ok2+zeroRestartMs, s.LastChangeMs)
}

func TestBrakeHoldsOnStaleOrNil(t *testing.T) {
	s := st(func(s *BrakeState) { s.Factor = 0.4 })
	require.Equal(t, s, NextBrake(s, hl(T-30_001, func(h *Health) { h.Api5xxPct = 9 }), T))
	require.Equal(t, s, NextBrake(s, nil, T))
}
