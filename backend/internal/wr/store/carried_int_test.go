//go:build int

package store_test

import (
	"fmt"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/dticket/backend/internal/wr/core"
	"github.com/dticket/backend/internal/wr/store"
)

// Carried buyers (spec 06 §6): sync_carried.lua mirrors PG's carried orders into `active` as carry:{orderId},
// and the same members with the same scores into the companion zset `carried`.

func TestSyncCarried(t *testing.T) {
	e := controllerEnv(t)
	s := e.s
	zset := func(key string) map[string]float64 {
		out := map[string]float64{}
		for _, z := range e.rdb.ZRangeWithScores(ctx, key, 0, -1).Val() {
			out[z.Member.(string)] = z.Score
		}
		return out
	}
	members := func() map[string]float64 { return zset(e.k.Active) }
	// consistent: `carried` is exactly the carry: members of `active`, same scores
	consistent := func(t *testing.T) {
		t.Helper()
		want := map[string]float64{}
		for m, sc := range members() {
			if strings.HasPrefix(m, store.CarryPrefix) {
				want[m] = sc
			}
		}
		require.Equal(t, want, zset(e.k.Carried))
	}
	sync := func(t *testing.T, m map[string]int64) (int64, int64) {
		t.Helper()
		a, r, err := s.SyncCarried(ctx, "L", m)
		require.NoError(t, err)
		consistent(t)
		return a, r
	}

	e.run(t, "adds the desired set, is idempotent, re-scores, removes what PG no longer names", func(t *testing.T) {
		now := e.redisNowMs(t)
		a, r := sync(t, map[string]int64{"o1": now + 60_000, "o2": now + 120_000})
		require.Equal(t, [2]int64{2, 0}, [2]int64{a, r})
		require.Equal(t, map[string]float64{"carry:o1": float64(now + 60_000), "carry:o2": float64(now + 120_000)}, members())

		a, r = sync(t, map[string]int64{"o1": now + 60_000, "o2": now + 120_000})
		require.Equal(t, [2]int64{0, 0}, [2]int64{a, r}, "a second sync of the same set changes nothing")

		a, r = sync(t, map[string]int64{"o2": now + 180_000})
		require.Equal(t, [2]int64{0, 1}, [2]int64{a, r})
		require.Equal(t, map[string]float64{"carry:o2": float64(now + 180_000)}, members(), "o1 left, o2 re-scored")

		a, r = sync(t, map[string]int64{})
		require.Equal(t, [2]int64{0, 1}, [2]int64{a, r})
		require.Empty(t, members())
	})

	e.run(t, "never touches admission members; a hold already expired is not added", func(t *testing.T) {
		now := e.redisNowMs(t)
		require.NoError(t, e.rdb.ZAdd(ctx, e.k.Active, zm(now+60_000, "jti-1"), zm(now-1_000, "jti-old"),
			zm(now+60_000, "carry:stale")).Err())
		require.NoError(t, e.rdb.ZAdd(ctx, e.k.Carried, zm(now+60_000, "carry:stale")).Err())
		a, r := sync(t, map[string]int64{"o1": now + 60_000, "o-past": now - 5_000})
		require.Equal(t, [2]int64{1, 1}, [2]int64{a, r})
		require.Equal(t, map[string]float64{"jti-1": float64(now + 60_000), "jti-old": float64(now - 1_000),
			"carry:o1": float64(now + 60_000)}, members())
	})

	e.run(t, "leader-gated: another id changes nothing", func(t *testing.T) {
		now := e.redisNowMs(t)
		_, _, err := s.SyncCarried(ctx, "X", map[string]int64{"o1": now + 60_000})
		require.True(t, isNotLeader(err), "%v", err)
		require.Empty(t, members())
	})

	e.run(t, "counters: activeCount counts carried buyers too, carried counts them apart (live only)", func(t *testing.T) {
		now := e.redisNowMs(t)
		require.NoError(t, e.rdb.ZAdd(ctx, e.k.Active, zm(now+60_000, "jti-1")).Err())
		sync(t, map[string]int64{"o1": now + 60_000, "o2": now + 60_000, "gone": now + 60_000})
		// "gone" expires in both (scores equal), not yet pruned: counted in neither
		require.NoError(t, e.rdb.ZAdd(ctx, e.k.Active, zm(now-1_000, "carry:gone")).Err())
		require.NoError(t, e.rdb.ZAdd(ctx, e.k.Carried, zm(now-1_000, "carry:gone")).Err())
		c, err := s.Counters(ctx)
		require.NoError(t, err)
		require.Equal(t, store.Counters{Ceiling: 500, ActiveCount: 3, Carried: 2}, c)
		require.EqualValues(t, 1, c.Admitted())
	})

	e.run(t, "redeem: carried buyers fill maxActive like admissions; one leaving frees one place", func(t *testing.T) {
		e.setCfg(t, 1_000_000, func(c *store.WrCfg) { c.MaxActive = 3 })
		for i, cid := range []string{"c1", "c2", "c3"} {
			e.putEntry(t, cid, store.Entry{Seq: i64(int64(i + 1)), Status: core.EntryWaiting})
		}
		e.setServing(t, 3)
		e.addPassed(t, 0, 3)
		now := e.redisNowMs(t)
		sync(t, map[string]int64{"o1": now + 600_000, "o2": now + 600_000})

		require.Equal(t, store.RedeemReserved, e.redeem(t, "c1", 1, "j1").Kind)
		full := e.redeem(t, "c2", 2, "j2")
		require.Equal(t, store.RedeemError, full.Kind, "%+v", full)
		require.Equal(t, core.ErrBusy, full.Code)
		require.Equal(t, "CHECKOUT_FULL", full.Details["reason"])

		// o1 paid: PG no longer names it
		sync(t, map[string]int64{"o2": now + 600_000})
		require.Equal(t, store.RedeemReserved, e.redeem(t, "c2", 2, "j2").Kind)
		require.Equal(t, core.ErrBusy, e.redeem(t, "c3", 3, "j3").Code)
		// the carried member expires by its score even with no sync (PG down): pruneActive drops it from both
		require.NoError(t, e.rdb.ZAdd(ctx, e.k.Active, zm(now-1, "carry:o2")).Err())
		require.NoError(t, e.rdb.ZAdd(ctx, e.k.Carried, zm(now-1, "carry:o2")).Err())
		_, err := s.PruneActive(ctx, "L")
		require.NoError(t, err)
		require.Zero(t, e.rdb.ZCard(ctx, e.k.Carried).Val())
		require.Equal(t, store.RedeemReserved, e.redeem(t, "c3", 3, "j3").Kind)
	})

	e.run(t, "a large set goes through in one call", func(t *testing.T) {
		now := e.redisNowMs(t)
		m := map[string]int64{}
		for i := range 20_000 {
			m[fmt.Sprintf("o%d", i)] = now + 60_000
		}
		a, _ := sync(t, m)
		require.EqualValues(t, 20_000, a)
		require.EqualValues(t, 20_000, e.rdb.ZCard(ctx, e.k.Active).Val())
		require.EqualValues(t, 20_000, e.rdb.ZCard(ctx, e.k.Carried).Val())
	})

	e.run(t, "`active` lost its carry: members (carried kept): the next sync puts them back, no duplicates", func(t *testing.T) {
		now := e.redisNowMs(t)
		want := map[string]int64{"o1": now + 60_000, "o2": now + 60_000}
		sync(t, want)
		require.NoError(t, e.rdb.ZRem(ctx, e.k.Active, "carry:o1", "carry:o2").Err())
		a, r := sync(t, want)
		require.Equal(t, [2]int64{2, 0}, [2]int64{a, r})
		require.Len(t, members(), 2)
	})

	e.run(t, "Redis flushed: a sync rebuilds both sets", func(t *testing.T) {
		now := e.redisNowMs(t)
		sync(t, map[string]int64{"o1": now + 60_000})
		require.NoError(t, e.rdb.FlushDB(ctx).Err())
		require.NoError(t, e.rdb.Set(ctx, e.k.Leader, "L", 0).Err())
		a, _ := sync(t, map[string]int64{"o1": now + 60_000})
		require.EqualValues(t, 1, a)
		require.Len(t, zset(e.k.Carried), 1)
	})

	e.run(t, "clearCarried (session ENDED): carry: members leave `active` and `carried`, admissions stay", func(t *testing.T) {
		now := e.redisNowMs(t)
		require.NoError(t, e.rdb.ZAdd(ctx, e.k.Active, zm(now+60_000, "jti-1")).Err())
		sync(t, map[string]int64{"o1": now + 60_000, "o2": now + 60_000})
		n, err := s.ClearCarried(ctx, "L")
		require.NoError(t, err)
		require.EqualValues(t, 2, n)
		require.Equal(t, map[string]float64{"jti-1": float64(now + 60_000)}, members())
		require.Zero(t, e.rdb.Exists(ctx, e.k.Carried).Val())
		n, err = s.ClearCarried(ctx, "L")
		require.NoError(t, err)
		require.Zero(t, n, "idempotent")
		_, err = s.ClearCarried(ctx, "X")
		require.True(t, isNotLeader(err), "%v", err)
	})

	e.run(t, "counters read `carried` with ZCOUNT, not by scanning `active`", func(t *testing.T) {
		now := e.redisNowMs(t)
		// a carry: member in `active` only (never synced) is not counted as carried: proof the count
		// comes from `carried`
		require.NoError(t, e.rdb.ZAdd(ctx, e.k.Active, zm(now+60_000, "carry:rogue"), zm(now+60_000, "jti-1")).Err())
		require.NoError(t, e.rdb.ZAdd(ctx, e.k.Carried, zm(now+60_000, "carry:o1")).Err())
		c, err := s.Counters(ctx)
		require.NoError(t, err)
		require.EqualValues(t, 2, c.ActiveCount)
		require.EqualValues(t, 1, c.Carried)
	})
}
