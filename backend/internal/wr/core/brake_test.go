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

func TestBrakeDropsToZeroOn5xx(t *testing.T) {
	n := NextBrake(st(nil), hl(T, func(h *Health) { h.Api5xxPct = 2.5 }), T)
	require.Equal(t, 0.0, n.Factor)
	require.Equal(t, i64(T), n.ZeroSinceMs)
	require.Equal(t, T, n.LastChangeMs)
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
	s := NextBrake(st(nil), hl(T, func(h *Health) { h.Api5xxPct = 5 }), T)
	require.Equal(t, 0.0, s.Factor)
	ok := func(pct float64, ts int64) *Health { return hl(ts, func(h *Health) { h.Api5xxPct = pct }) }
	tt := T + 5000
	s = NextBrake(s, ok(0.5, tt), tt)
	require.Equal(t, 0.0, s.Factor)
	require.Equal(t, i64(tt), s.OkSinceMs)
	okStart := tt
	for tt += 5000; tt < okStart+60_000; tt += 5000 {
		s = NextBrake(s, ok(0.5, tt), tt)
		require.Equal(t, 0.0, s.Factor)
	}
	s = NextBrake(s, ok(1.5, tt), tt)
	require.Equal(t, 0.0, s.Factor)
	require.Nil(t, s.OkSinceMs)
	ok2 := tt + 5000
	s = NextBrake(s, ok(0.1, ok2), ok2)
	s = NextBrake(s, ok(0.1, ok2+60_000), ok2+60_000)
	require.Equal(t, 0.2, s.Factor)
	require.Nil(t, s.ZeroSinceMs)
	require.Equal(t, ok2+60_000, s.LastChangeMs)
}

func TestBrakeHoldsOnStaleOrNil(t *testing.T) {
	s := st(func(s *BrakeState) { s.Factor = 0.4 })
	require.Equal(t, s, NextBrake(s, hl(T-30_001, func(h *Health) { h.Api5xxPct = 9 }), T))
	require.Equal(t, s, NextBrake(s, nil, T))
}
