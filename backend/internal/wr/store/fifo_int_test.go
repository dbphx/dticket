//go:build int

package store_test

import (
	"fmt"
	"sync"
	"testing"
	"time"

	"github.com/redis/go-redis/v9"
	"github.com/stretchr/testify/require"

	"github.com/dticket/backend/internal/wr/core"
	"github.com/dticket/backend/internal/wr/store"
)

// GO-API-142: FIFO among called buyers when the checkout is the constraint (spec 06 §7.3 step 10a).
// Live dev 2026-12-06: maxActive = 1, seq 8 and 9 both called, 9 redeemed 33 ms before 8 and won the only
// place; 8 then got WR_BUSY for two minutes while the board said its number was being called.
func TestRedeemFIFO(t *testing.T) {
	e := startEnv(t)

	// two buyers join (seq 1 and 2) and both are called at activeClock 0; clock now at `now`
	twoCalled := func(t *testing.T, maxActive, now int64) (lo, hi int64) {
		t.Helper()
		e.patchCfg(t, "maxActive", maxActive)
		lo = seqOf(t, e.join(t, "low", nil))
		hi = seqOf(t, e.join(t, "high", nil))
		e.setServing(t, hi)
		e.addPassed(t, 0, hi)
		e.setActiveClock(t, now)
		return lo, hi
	}
	busy := func(t *testing.T, r store.RedeemOutcome, reason string) {
		t.Helper()
		require.Equal(t, store.RedeemError, r.Kind, "%+v", r)
		require.Equal(t, core.ErrBusy, r.Code)
		require.Equal(t, reason, r.Details["reason"], "%+v", r.Details)
	}

	e.run(t, "maxActive 1: the higher number redeeming first does not take the place of a lower called one", func(t *testing.T) {
		lo, hi := twoCalled(t, 1, 1_000)
		busy(t, e.redeem(t, "high", hi, "jh"), "QUEUE_AHEAD")
		require.Equal(t, store.RedeemReserved, e.redeem(t, "low", lo, "jl").Kind)
		// the place is taken now: the higher number waits for a free one, as before
		busy(t, e.redeem(t, "high", hi, "jh"), "CHECKOUT_FULL")
		require.Equal(t, []string{"jl"}, e.rdb.ZRange(ctx, e.k.Active, 0, -1).Val())
	})

	e.run(t, "a lower number that never shows up stops holding the place after the grace", func(t *testing.T) {
		lo, hi := twoCalled(t, 1, 1_000)
		busy(t, e.redeem(t, "high", hi, "jh"), "QUEUE_AHEAD")
		e.setActiveClock(t, core.LineLiveMs+1)
		require.Equal(t, store.RedeemReserved, e.redeem(t, "high", hi, "jh").Kind)
		// the late one is still inside its redeem window: it waits for a place like anyone else
		busy(t, e.redeem(t, "low", lo, "jl"), "CHECKOUT_FULL")
	})

	e.run(t, "a lower number that tried and stopped retrying stops holding the place", func(t *testing.T) {
		lo, hi := twoCalled(t, 1, 1_000)
		// low is admitted, its place freed, then it comes back refused (place full), then goes quiet
		e.patchCfg(t, "maxActive", 0)
		busy(t, e.redeem(t, "low", lo, "jl"), "CHECKOUT_FULL")
		e.patchCfg(t, "maxActive", 1)
		busy(t, e.redeem(t, "high", hi, "jh"), "QUEUE_AHEAD")
		old := e.redisNowMs(t) - core.LineLiveMs - 1
		require.NoError(t, e.rdb.ZAdd(ctx, e.k.Door, redis.Z{Score: float64(old), Member: "low"}).Err())
		require.Equal(t, store.RedeemReserved, e.redeem(t, "high", hi, "jh").Kind)
	})

	e.run(t, "a lower number that leaves frees the place at once", func(t *testing.T) {
		_, hi := twoCalled(t, 1, 1_000)
		busy(t, e.redeem(t, "high", hi, "jh"), "QUEUE_AHEAD")
		left, err := e.s.Leave(ctx, "low")
		require.NoError(t, err)
		require.True(t, left)
		require.Equal(t, store.RedeemReserved, e.redeem(t, "high", hi, "jh").Kind)
	})

	e.run(t, "places to spare: a higher number goes in at once (no extra latency)", func(t *testing.T) {
		lo, hi := twoCalled(t, 21_000, 1_000)
		require.Equal(t, store.RedeemReserved, e.redeem(t, "high", hi, "jh").Kind)
		require.Equal(t, store.RedeemReserved, e.redeem(t, "low", lo, "jl").Kind)
	})

	e.run(t, "two places, three called: the highest waits only while both lower ones are alive", func(t *testing.T) {
		e.patchCfg(t, "maxActive", 2)
		a := seqOf(t, e.join(t, "a", nil))
		b := seqOf(t, e.join(t, "b", nil))
		c := seqOf(t, e.join(t, "c", nil))
		e.setServing(t, c)
		e.addPassed(t, 0, c)
		e.setActiveClock(t, 1_000)
		busy(t, e.redeem(t, "c", c, "jc"), "QUEUE_AHEAD")
		require.Equal(t, store.RedeemReserved, e.redeem(t, "b", b, "jb").Kind) // 2 free, 1 lower alive (a)
		busy(t, e.redeem(t, "c", c, "jc"), "QUEUE_AHEAD") // 1 free, a still alive
		require.Equal(t, store.RedeemReserved, e.redeem(t, "a", a, "ja").Kind)
	})

	e.run(t, "a hard pause longer than the grace keeps the order: waiters refused WR_PAUSED stay alive", func(t *testing.T) {
		lo, hi := twoCalled(t, 1, 1_000)
		future := float64(e.redisNowMs(t) + 600_000)
		require.NoError(t, e.rdb.ZAdd(ctx, e.k.Active, redis.Z{Score: future, Member: "someone"}).Err())
		busy(t, e.redeem(t, "low", lo, "jl"), "CHECKOUT_FULL")
		busy(t, e.redeem(t, "high", hi, "jh"), "CHECKOUT_FULL")
		e.patchCfg(t, "hardPause", "1")
		// > LineLiveMs of pause: both last seen long ago, then both retry during the pause
		old := float64(e.redisNowMs(t) - core.LineLiveMs - 5_000)
		require.NoError(t, e.rdb.ZAdd(ctx, e.k.Door, redis.Z{Score: old, Member: "low"}, redis.Z{Score: old, Member: "high"}).Err())
		for _, b := range []struct {
			cid string
			seq int64
		}{{"low", lo}, {"high", hi}} {
			r := e.redeem(t, b.cid, b.seq, "j")
			require.Equal(t, core.ErrPaused, r.Code, "%+v", r)
		}
		// resume with the place free: the higher one retries first and still waits for the lower one
		e.patchCfg(t, "hardPause", "0")
		require.NoError(t, e.rdb.ZRem(ctx, e.k.Active, "someone").Err())
		busy(t, e.redeem(t, "high", hi, "jh"), "QUEUE_AHEAD")
		require.Equal(t, store.RedeemReserved, e.redeem(t, "low", lo, "jl").Kind)
	})

	e.run(t, "a rolled-back lower buyer keeps its place for the retry", func(t *testing.T) {
		lo, hi := twoCalled(t, 1, 1_000)
		require.Equal(t, store.RedeemReserved, e.redeem(t, "low", lo, "jl").Kind)
		ok, err := e.s.RollbackAdmission(ctx, "low", "jl")
		require.NoError(t, err)
		require.True(t, ok)
		e.setActiveClock(t, core.LineLiveMs+5_000) // past the called-time grace: the door keeps it alive
		busy(t, e.redeem(t, "high", hi, "jh"), "QUEUE_AHEAD")
		require.Equal(t, store.RedeemReserved, e.redeem(t, "low", lo, "jl2").Kind)
	})

	e.run(t, "a lower member revoked, or rejoined with a new number, does not hold the place", func(t *testing.T) {
		_, hi := twoCalled(t, 1, 1_000)
		require.NoError(t, e.s.RevokeCustomer(ctx, "low", nil))
		require.Equal(t, store.RedeemReserved, e.redeem(t, "high", hi, "jh").Kind)

		require.NoError(t, e.rdb.FlushDB(ctx).Err())
		e.setCfg(t, 1_000_000)
		lo, hi := twoCalled(t, 1, 1_000)
		e.putEntry(t, "low", store.Entry{Seq: i64(lo), Status: core.EntryExpired})
		require.Greater(t, seqOf(t, e.join(t, "low", nil)), hi) // back at the end of the line
		require.Equal(t, store.RedeemReserved, e.redeem(t, "high", hi, "jh").Kind)
	})

	e.run(t, "the tick prunes dead members: more than one scan of no-shows below, the live buyer gets in", func(t *testing.T) {
		e.leader(t, "L", time.Minute)
		e.patchCfg(t, "maxActive", 1)
		const dead = 300
		for i := 1; i <= dead; i++ {
			cid := fmt.Sprintf("gone-%d", i)
			e.putEntry(t, cid, store.Entry{Seq: i64(int64(i)), Status: core.EntryWaiting})
			require.NoError(t, e.rdb.ZAdd(ctx, e.k.Line, redis.Z{Score: float64(i), Member: cid}).Err())
		}
		e.addPassed(t, 0, dead) // the no-shows were called at activeClock 0
		live := int64(dead + 1)
		e.putEntry(t, "live", store.Entry{Seq: i64(live), Status: core.EntryWaiting})
		require.NoError(t, e.rdb.ZAdd(ctx, e.k.Line, redis.Z{Score: float64(live), Member: "live"}).Err())
		e.addPassed(t, 100_000, live)
		e.setServing(t, live)
		e.setActiveClock(t, 100_000)
		n, err := e.s.PruneLine(ctx, "L")
		require.NoError(t, err)
		require.EqualValues(t, dead, n)
		require.Equal(t, store.RedeemReserved, e.redeem(t, "live", live, "jl").Kind)
		_, err = e.s.PruneLine(ctx, "other")
		require.ErrorIs(t, err, store.ErrNotLeader)
	})

	e.run(t, "concurrent redeems (many queue-http replicas): the lowest called number always gets the one place", func(t *testing.T) {
		for round := 0; round < 20; round++ {
			require.NoError(t, e.rdb.FlushDB(ctx).Err())
			e.setCfg(t, 1_000_000)
			lo, hi := twoCalled(t, 1, 1_000)
			var wg sync.WaitGroup
			var rl, rh store.RedeemOutcome
			wg.Add(2)
			go func() { defer wg.Done(); rh = e.redeem(t, "high", hi, "jh") }()
			go func() { defer wg.Done(); rl = e.redeem(t, "low", lo, "jl") }()
			wg.Wait()
			require.Equal(t, store.RedeemReserved, rl.Kind, "round %d: %+v", round, rl)
			require.Equal(t, store.RedeemError, rh.Kind, "round %d: %+v", round, rh)
		}
	})
}
