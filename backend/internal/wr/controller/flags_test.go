package controller

import (
	"sort"
	"testing"

	"github.com/stretchr/testify/require"
)

// Port of apps/queue/test/controller/flags.test.ts (spec 06 §8.2: rules only flag, never revoke).

var flagT = t0 // Date.UTC(2026, 11, 1, 3, 0, 0)
const hour = int64(3_600_000)

func sp(s string) *string { return &s }
func ip64(v int64) *int64 { return &v }

func ev(mods ...func(*JoinEvent)) JoinEvent {
	e := JoinEvent{Kind: "join", Cid: "c1", IP: sp("10.0.0.1"), DeviceHash: sp("d1"), At: flagT, PrequeueAt: flagT - 60_000}
	for _, m := range mods {
		m(&e)
	}
	return e
}

func recent(mods ...func(*RecentIndex)) RecentIndex {
	r := RecentIndex{IPAccounts: 1, DeviceAccounts: 1}
	for _, m := range mods {
		m(&r)
	}
	return r
}

func rules(hits []FlagHit) []string {
	out := []string{}
	for _, h := range hits {
		out = append(out, string(h.Rule))
	}
	sort.Strings(out)
	return out
}

func TestEvaluateFlags(t *testing.T) {
	t.Run("nothing fires for an ordinary join", func(t *testing.T) {
		require.Empty(t, EvaluateFlags(ev(), recent()))
	})

	t.Run("IP_FANOUT: more than 8 accounts on one IP in 10 min (score 30)", func(t *testing.T) {
		require.Empty(t, EvaluateFlags(ev(), recent(func(r *RecentIndex) { r.IPAccounts = 8 })))
		hits := EvaluateFlags(ev(), recent(func(r *RecentIndex) { r.IPAccounts = 9 }))
		require.Equal(t, []FlagHit{{Rule: FlagIPFanout, Score: 30, Details: map[string]any{"ip": "10.0.0.1", "accounts": int64(9)}}}, hits)
	})

	t.Run("IP_FANOUT needs an IP", func(t *testing.T) {
		require.Empty(t, EvaluateFlags(ev(func(e *JoinEvent) { e.IP = nil }), recent(func(r *RecentIndex) { r.IPAccounts = 50 })))
	})

	t.Run("DEVICE_FANOUT fires at the 4th account on a device_hash (score 50)", func(t *testing.T) {
		require.Empty(t, EvaluateFlags(ev(), recent(func(r *RecentIndex) { r.DeviceAccounts = 3 })))
		hits := EvaluateFlags(ev(), recent(func(r *RecentIndex) { r.DeviceAccounts = 4 }))
		require.Equal(t, []FlagHit{{Rule: FlagDeviceFanout, Score: 50, Details: map[string]any{"deviceHash": "d1", "accounts": int64(4)}}}, hits)
		require.Empty(t, EvaluateFlags(ev(func(e *JoinEvent) { e.DeviceHash = nil }), recent(func(r *RecentIndex) { r.DeviceAccounts = 9 })))
	})

	t.Run("NEW_ACCOUNT_BURST", func(t *testing.T) {
		young := flagT - hour
		base := ev(func(e *JoinEvent) { e.AccountCreatedAt = ip64(young); e.PrequeueAt = flagT - 60_000 })
		n := func(v int64) RecentIndex { return recent(func(r *RecentIndex) { r.NewAccountsSameSubnet = v }) }
		require.Empty(t, EvaluateFlags(base, n(21)))
		require.Equal(t, []string{"NEW_ACCOUNT_BURST"}, rules(EvaluateFlags(base, n(22))))
		require.Equal(t, 40, EvaluateFlags(base, n(22))[0].Score)
		old := base
		old.AccountCreatedAt = ip64(flagT - 25*hour)
		require.Empty(t, EvaluateFlags(old, n(99)))
		late := base
		late.PrequeueAt = flagT - 121_000
		require.Empty(t, EvaluateFlags(late, n(99)))
		early := base
		early.PrequeueAt = flagT + 1
		require.Empty(t, EvaluateFlags(early, n(99)))
		unknown := base
		unknown.AccountCreatedAt = nil
		require.Empty(t, EvaluateFlags(unknown, n(99)))
	})

	t.Run("SUPERHUMAN_REDEEM", func(t *testing.T) {
		r := ev(func(e *JoinEvent) { e.Kind = "redeem"; e.RedeemLatencyMs = ip64(120) })
		fast := func(v int64) RecentIndex { return recent(func(x *RecentIndex) { x.FastRedeemAccounts = v }) }
		require.Empty(t, EvaluateFlags(r, fast(1)))
		// GO-API-124 F7: 3 accounts of one device (was 2 of one IP or device: 251 real buyers behind one IP flagged)
		require.Empty(t, EvaluateFlags(r, fast(2)))
		require.Equal(t, []FlagHit{{Rule: FlagSuperhumanRedeem, Score: 40, Details: map[string]any{"latencyMs": int64(120), "accounts": int64(3)}}},
			EvaluateFlags(r, fast(3)))
		slow := r
		slow.RedeemLatencyMs = ip64(300)
		require.Empty(t, EvaluateFlags(slow, fast(5)))
		slower := r
		slower.RedeemLatencyMs = ip64(5000)
		require.Empty(t, EvaluateFlags(slower, recent(func(x *RecentIndex) { x.DeviceAccounts = 9; x.IPAccounts = 99 })))
	})

	t.Run("TURNSTILE_LOWSCORE (score 20)", func(t *testing.T) {
		require.Equal(t, []FlagHit{{Rule: FlagTurnstileLowScore, Score: 20, Details: map[string]any{}}},
			EvaluateFlags(ev(func(e *JoinEvent) { e.TurnstileLowScore = true }), recent()))
	})

	t.Run("several rules can fire together; scores follow the table", func(t *testing.T) {
		hits := EvaluateFlags(ev(func(e *JoinEvent) { e.TurnstileLowScore = true }), recent(func(r *RecentIndex) { r.IPAccounts = 9; r.DeviceAccounts = 4 }))
		require.Equal(t, []string{"DEVICE_FANOUT", "IP_FANOUT", "TURNSTILE_LOWSCORE"}, rules(hits))
		sum := 0
		for _, h := range hits {
			sum += h.Score
		}
		require.Equal(t, 100, sum)
		require.Equal(t, map[FlagRule]int{
			FlagIPFanout: 30, FlagDeviceFanout: 50, FlagNewAccountBurst: 40, FlagSuperhumanRedeem: 40, FlagTurnstileLowScore: 20,
		}, FlagScores)
	})
}

func TestSubnetOf(t *testing.T) {
	require.Equal(t, sp("10.0.0"), SubnetOf(sp("10.0.0.1")))
	require.Equal(t, sp("10.0.0"), SubnetOf(sp("::ffff:10.0.0.1")))
	require.Equal(t, sp("2001:db8:1"), SubnetOf(sp("2001:DB8:1:2::5")))
	require.Nil(t, SubnetOf(nil))
	require.Nil(t, SubnetOf(sp("nope")))
}
