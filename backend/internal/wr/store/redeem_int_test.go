//go:build int

package store_test

import (
	"fmt"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/dticket/backend/internal/wr/core"
	"github.com/dticket/backend/internal/wr/store"
)

func TestRedeem(t *testing.T) {
	e := startEnv(t)
	s := e.s

	// called: cid holds seq, N has reached seq at activeClock calledAt, clock now at now.
	called := func(t *testing.T, cid string, seq, calledAt, now int64) {
		t.Helper()
		e.putEntry(t, cid, store.Entry{Seq: i64(seq), Status: core.EntryWaiting})
		e.setServing(t, seq)
		e.addPassed(t, calledAt, seq)
		e.setActiveClock(t, now)
	}
	zrange := func() []string { return e.rdb.ZRange(ctx, e.k.Active, 0, -1).Val() }
	errOf := func(code core.ErrorCode, r store.RedeemOutcome) {
		t.Helper()
		require.Equal(t, store.RedeemError, r.Kind, "%+v", r)
		require.Equal(t, code, r.Code)
	}

	e.run(t, "reserves an admission: ZADD active, status ADMITTED without JWT, exp from Redis TIME", func(t *testing.T) {
		called(t, "c1", 1, 0, 0)
		before := time.Now().UnixMilli()
		r := e.redeem(t, "c1", 1, "j1")
		require.Equal(t, store.RedeemReserved, r.Kind)
		require.Equal(t, "j1", r.Jti)
		require.GreaterOrEqual(t, r.Exp, before+900_000-2_000)
		require.LessOrEqual(t, r.Exp, time.Now().UnixMilli()+900_000+2_000)
		require.Equal(t, float64(r.Exp), e.rdb.ZScore(ctx, e.k.Active, "j1").Val())
		require.Equal(t, store.Entry{Seq: i64(1), Status: core.EntryAdmitted, FirstTryAt: i64(0), Jti: str("j1"), AdmExp: i64(r.Exp)}, unstamped(*e.getEntry(t, "c1")))
	})

	e.run(t, "W5: redeem with stale ticket seq gives WR_TICKET_STALE with details.seq", func(t *testing.T) {
		called(t, "c1", 3, 0, 0)
		r := e.redeem(t, "c1", 2, "j1")
		require.Equal(t, store.RedeemOutcome{Kind: store.RedeemError, Code: core.ErrTicketStale, Details: map[string]any{"seq": float64(3)}}, r)
	})

	e.run(t, "redeem order: revoked > admitted-existing > used/abandoned/expired > null seq > stale > not yet > paused > expired-window", func(t *testing.T) {
		live := time.Now().UnixMilli() + 600_000
		// 1 beats 2: revoked even though holding a live admission
		e.putEntry(t, "a", store.Entry{Seq: i64(1), Status: core.EntryAdmitted, Jti: str("ja"), AdmExp: i64(live), AdmJwt: str("jwt-a")})
		e.revokeCid(t, "a")
		errOf(core.ErrRevoked, e.redeem(t, "a", 1, "x"))
		e.putEntry(t, "a2", store.Entry{Seq: i64(1), Status: core.EntryRevoked})
		errOf(core.ErrRevoked, e.redeem(t, "a2", 1, "x"))

		// 2 beats 5: admitted-existing even with a stale ticket
		e.putEntry(t, "b", store.Entry{Seq: i64(1), Status: core.EntryAdmitted, Jti: str("jb"), AdmExp: i64(live), AdmJwt: str("jwt-b")})
		require.Equal(t, store.RedeemOutcome{Kind: store.RedeemAdmittedExisting, AdmJwt: "jwt-b"}, e.redeem(t, "b", 99, "x"))

		// 3 beats 5: used/abandoned/expired even with a stale ticket
		for _, st := range []core.EntryStatus{core.EntryUsedUp, core.EntryAbandoned, core.EntryExpired} {
			e.putEntry(t, "c", store.Entry{Seq: i64(1), Status: st})
			errOf(core.ErrTicketExpired, e.redeem(t, "c", 99, "x"))
		}
		// an ADMITTED entry whose admission ran out counts as USED_UP
		e.putEntry(t, "c2", store.Entry{Seq: i64(1), Status: core.EntryAdmitted, Jti: str("jc"), AdmExp: i64(time.Now().UnixMilli() - 60_000), AdmJwt: str("j")})
		errOf(core.ErrTicketExpired, e.redeem(t, "c2", 1, "x"))
		require.Equal(t, core.EntryUsedUp, e.getEntry(t, "c2").Status)

		// 4 beats 5: null seq (pre-queue) even with a ticket seq
		e.putEntry(t, "d", store.Entry{Status: core.EntryPre})
		errOf(core.ErrNotYet, e.redeem(t, "d", 5, "x"))

		// 5 beats 6: stale even though seq > serving
		e.setServing(t, 10)
		e.putEntry(t, "e", store.Entry{Seq: i64(20), Status: core.EntryWaiting})
		r := e.redeem(t, "e", 19, "x")
		errOf(core.ErrTicketStale, r)
		require.Equal(t, map[string]any{"seq": float64(20)}, r.Details)

		// 6 beats 7: not yet even while hard-paused
		e.patchCfg(t, "state", "PAUSED", "hardPause", "1")
		require.Equal(t, store.RedeemOutcome{Kind: store.RedeemError, Code: core.ErrNotYet, Details: map[string]any{"serving": float64(10)}}, e.redeem(t, "e", 20, "x"))

		// 7 beats 8: paused even when the window has run out
		e.addPassed(t, 0, 10)
		e.setActiveClock(t, 10_000_000)
		e.putEntry(t, "f", store.Entry{Seq: i64(5), Status: core.EntryWaiting})
		errOf(core.ErrPaused, e.redeem(t, "f", 5, "x"))
		e.patchCfg(t, "state", "ACTIVE", "hardPause", "0", "brakeFactor", "0")
		errOf(core.ErrPaused, e.redeem(t, "f", 5, "x"))
		require.Nil(t, e.getEntry(t, "f").FirstTryAt)

		// 8 beats 10: expired even when active is full
		e.patchCfg(t, "brakeFactor", "1", "maxActive", "0")
		errOf(core.ErrTicketExpired, e.redeem(t, "f", 5, "x"))
		require.Equal(t, core.EntryExpired, e.getEntry(t, "f").Status)
		require.Zero(t, e.rdb.ZCard(ctx, e.k.Active).Val())
	})

	e.run(t, "state and cfg gates: missing cfg / RECOVERING is WR_RECOVERING, OFF is WR_OFF, missing entry is WR_TICKET_EXPIRED", func(t *testing.T) {
		called(t, "c1", 1, 0, 0)
		e.patchCfg(t, "state", "RECOVERING")
		errOf(core.ErrRecovering, e.redeem(t, "c1", 1, "x"))
		e.patchCfg(t, "state", "OFF")
		errOf(core.ErrOff, e.redeem(t, "c1", 1, "x"))
		require.NoError(t, e.rdb.Del(ctx, e.k.Cfg).Err())
		errOf(core.ErrRecovering, e.redeem(t, "c1", 1, "x"))
		e.setCfg(t, 1_000_000)
		errOf(core.ErrTicketExpired, e.redeem(t, "nobody", 1, "x"))
		// PREQUEUE / OPENING: nobody is called yet
		for _, st := range []string{"PREQUEUE", "OPENING"} {
			e.patchCfg(t, "state", st)
			errOf(core.ErrNotYet, e.redeem(t, "c1", 1, "x"))
		}
	})

	e.run(t, "W8: bucket allows <= burst + rate*t under 5000 concurrent redeems", func(t *testing.T) {
		const rate, burst, n = 100, 50, 5000
		e.setCfg(t, 1_000_000, func(c *store.WrCfg) { c.Rate, c.Burst, c.MaxActive = rate, burst, 1_000_000 })
		p := e.rdb.Pipeline()
		for i := 1; i <= n; i++ {
			p.HSet(ctx, e.k.Entry(fmt.Sprintf("c%d", i)), map[string]string{
				"seq": fmt.Sprint(i), "status": "WAITING", "firstTryAt": "", "jti": "", "admExp": "", "admJwt": "", "holdsUsed": "0",
			})
		}
		_, err := p.Exec(ctx)
		require.NoError(t, err)
		e.setServing(t, n)
		e.addPassed(t, 0, n)
		e.setActiveClock(t, 0)

		t0 := time.Now()
		res := make([]store.RedeemOutcome, n)
		var wg sync.WaitGroup
		for i := 0; i < n; i++ {
			wg.Add(1)
			go func() {
				defer wg.Done()
				r, err := s.Redeem(ctx, fmt.Sprintf("c%d", i+1), int64(i+1), fmt.Sprintf("j%d", i+1))
				if err == nil {
					res[i] = r
				}
			}()
		}
		wg.Wait()
		sec := time.Since(t0).Seconds()
		ok, busy := 0, 0
		for _, r := range res {
			if r.Kind == store.RedeemReserved {
				ok++
			}
			if r.Kind == store.RedeemError && r.Code == core.ErrBusy {
				busy++
			}
		}
		require.Equal(t, n, ok+busy)
		require.GreaterOrEqual(t, ok, burst)
		require.LessOrEqual(t, float64(ok), float64(burst)+rate*sec)
		require.EqualValues(t, ok, e.rdb.ZCard(ctx, e.k.Active).Val())
	})

	e.run(t, "bucket refills at rate x brakeFactor, capped at burst", func(t *testing.T) {
		e.setCfg(t, 1_000_000, func(c *store.WrCfg) { c.Rate, c.Burst, c.BrakeFactor = 10, 2, 0.5 })
		e.setServing(t, 100)
		e.addPassed(t, 0, 100)
		for i := int64(1); i <= 4; i++ {
			e.putEntry(t, fmt.Sprintf("c%d", i), store.Entry{Seq: i64(i), Status: core.EntryWaiting})
		}
		// bucket was idle a long time: capped at burst = 2
		require.NoError(t, e.rdb.HSet(ctx, e.k.Bucket1, "tokens", "0", "ts", fmt.Sprint(time.Now().UnixMilli()-3_600_000)).Err())
		require.Equal(t, store.RedeemReserved, e.redeem(t, "c1", 1, "j1").Kind)
		require.Equal(t, store.RedeemReserved, e.redeem(t, "c2", 2, "j2").Kind)
		errOf(core.ErrBusy, e.redeem(t, "c3", 3, "j3"))
		// effective rate 5/s: one token per 200 ms
		time.Sleep(260 * time.Millisecond)
		require.Equal(t, store.RedeemReserved, e.redeem(t, "c3", 3, "j3").Kind)
		errOf(core.ErrBusy, e.redeem(t, "c4", 4, "j4"))
	})

	e.run(t, "W9: hard pause does not consume redeemWindow (activeClock frozen)", func(t *testing.T) {
		// call number 10, advance activeClock 100 s, stop counting for 1200 s, advance 100 s more: redeem OK
		e.leader(t, "L", 10*time.Second)
		for i := 1; i <= 10; i++ {
			e.join(t, fmt.Sprintf("c%d", i), nil)
		}
		sv, ac := e.advance(t, "L", 10, 0, true)
		require.Equal(t, [2]int64{10, 0}, [2]int64{sv, ac})
		e.advance(t, "L", 0, 100_000, true)
		e.patchCfg(t, "state", "PAUSED", "hardPause", "1")
		errOf(core.ErrPaused, e.redeem(t, "c10", 10, "j"))
		sv, ac = e.advance(t, "L", 0, 1_200_000, false)
		require.Equal(t, [2]int64{10, 100_000}, [2]int64{sv, ac})
		e.patchCfg(t, "state", "ACTIVE", "hardPause", "0")
		sv, ac = e.advance(t, "L", 0, 100_000, true)
		require.Equal(t, [2]int64{10, 200_000}, [2]int64{sv, ac})
		require.Equal(t, store.RedeemReserved, e.redeem(t, "c10", 10, "j").Kind)
		// control: with the clock counting through the pause the window would be gone
		e.advance(t, "L", 0, 1_200_000, true)
		errOf(core.ErrTicketExpired, e.redeem(t, "c9", 9, "j9"))
	})

	e.run(t, "429 retries never expire once first try is inside window", func(t *testing.T) {
		e.setCfg(t, 1_000_000, func(c *store.WrCfg) { c.MaxActive = 0 })
		called(t, "c1", 1, 0, 500_000)
		full := e.redeem(t, "c1", 1, "j")
		errOf(core.ErrBusy, full)
		require.Equal(t, map[string]any{"reason": "CHECKOUT_FULL", "maxActive": float64(0), "door": float64(1)}, full.Details) // step 10: why the turn waits
		require.EqualValues(t, 500_000, *e.getEntry(t, "c1").FirstTryAt)
		e.setActiveClock(t, 5_000_000)
		errOf(core.ErrBusy, e.redeem(t, "c1", 1, "j"))
		require.EqualValues(t, 500_000, *e.getEntry(t, "c1").FirstTryAt)
		// also via an empty bucket (step 11)
		e.patchCfg(t, "maxActive", "10", "rate", "0", "burst", "0")
		errOf(core.ErrBusy, e.redeem(t, "c1", 1, "j"))
		e.patchCfg(t, "rate", "70", "burst", "140")
		require.NoError(t, e.rdb.Del(ctx, e.k.Bucket1).Err())
		require.Equal(t, store.RedeemReserved, e.redeem(t, "c1", 1, "j").Kind)
		// a first try after the window still expires
		called(t, "c2", 2, 0, 600_001)
		errOf(core.ErrTicketExpired, e.redeem(t, "c2", 2, "j2"))
	})

	e.run(t, "expired admissions do not count against maxActive", func(t *testing.T) {
		e.setCfg(t, 1_000_000, func(c *store.WrCfg) { c.MaxActive = 1 })
		called(t, "c1", 1, 0, 0)
		require.NoError(t, e.rdb.ZAdd(ctx, e.k.Active, zm(time.Now().UnixMilli()-1_000, "old")).Err())
		require.Equal(t, store.RedeemReserved, e.redeem(t, "c1", 1, "j1").Kind)
		e.putEntry(t, "c2", store.Entry{Seq: i64(1), Status: core.EntryWaiting})
		errOf(core.ErrBusy, e.redeem(t, "c2", 1, "j2"))
	})

	e.run(t, "redeem idempotent: second call returns same admJwt after CommitAdmission", func(t *testing.T) {
		called(t, "c1", 1, 0, 0)
		require.Equal(t, store.RedeemReserved, e.redeem(t, "c1", 1, "j1").Kind)
		// between reserve and commit: PENDING (HTTP settles it from PG), nothing new reserved
		p := e.redeem(t, "c1", 1, "j2")
		require.Equal(t, store.RedeemPending, p.Kind)
		require.Equal(t, "j1", p.Jti)
		require.EqualValues(t, 1, p.Seq)
		require.NotZero(t, p.ReservedAt)
		pa, err := s.PendingAdmission(ctx, "c1")
		require.NoError(t, err)
		require.Equal(t, &store.PendingAdmission{Jti: "j1", Seq: 1, ReservedAt: p.ReservedAt}, pa)
		_, err = s.CommitAdmission(ctx, "c1", "j1", "jwt-1")
		require.NoError(t, err)
		want := store.RedeemOutcome{Kind: store.RedeemAdmittedExisting, AdmJwt: "jwt-1"}
		require.Equal(t, want, e.redeem(t, "c1", 1, "j3"))
		require.Equal(t, want, e.redeem(t, "c1", 1, "j4"))
		require.Equal(t, []string{"j1"}, zrange())
		// commit with a different jti is ignored
		_, err = s.CommitAdmission(ctx, "c1", "other", "jwt-x")
		require.NoError(t, err)
		require.Equal(t, "jwt-1", *e.getEntry(t, "c1").AdmJwt)
	})

	e.run(t, "RollbackAdmission frees the slot and returns the entry to WAITING", func(t *testing.T) {
		called(t, "c1", 1, 0, 1_000)
		e.redeem(t, "c1", 1, "j1")
		_, err := s.RollbackAdmission(ctx, "c1", "j1")
		require.NoError(t, err)
		require.Zero(t, e.rdb.ZCard(ctx, e.k.Active).Val())
		require.Equal(t, store.Entry{Seq: i64(1), Status: core.EntryWaiting, FirstTryAt: i64(1_000)}, unstamped(*e.getEntry(t, "c1")))
		r := e.redeem(t, "c1", 1, "j2")
		require.Equal(t, store.RedeemReserved, r.Kind)
		require.Equal(t, "j2", r.Jti)
		// rollback of a stale jti does not touch the newer admission
		_, err = s.RollbackAdmission(ctx, "c1", "j1")
		require.NoError(t, err)
		require.Equal(t, "j2", *e.getEntry(t, "c1").Jti)
	})

	e.run(t, "Review#5: e:{cid} TTL is refreshed on write and >= 23h", func(t *testing.T) {
		min := 23 * time.Hour
		e.join(t, "c1", nil)
		key := e.k.Entry("c1")
		require.GreaterOrEqual(t, e.rdb.TTL(ctx, key).Val(), min)
		e.setServing(t, 1)
		e.addPassed(t, 0, 1)
		require.NoError(t, e.rdb.Expire(ctx, key, 100*time.Second).Err())
		require.Equal(t, store.RedeemReserved, e.redeem(t, "c1", 1, "j1").Kind)
		require.GreaterOrEqual(t, e.rdb.TTL(ctx, key).Val(), min)
		// rollback only undoes an uncommitted reservation, so it runs before the commit
		require.NoError(t, e.rdb.Expire(ctx, key, 100*time.Second).Err())
		ok, err := s.RollbackAdmission(ctx, "c1", "j1")
		require.NoError(t, err)
		require.True(t, ok)
		require.GreaterOrEqual(t, e.rdb.TTL(ctx, key).Val(), min)
		require.Equal(t, store.RedeemReserved, e.redeem(t, "c1", 1, "j2").Kind)
		require.NoError(t, e.rdb.Expire(ctx, key, 100*time.Second).Err())
		_, err = s.CommitAdmission(ctx, "c1", "j2", "jwt")
		require.NoError(t, err)
		require.GreaterOrEqual(t, e.rdb.TTL(ctx, key).Val(), min)
		e.join(t, "c2", nil)
		key2 := e.k.Entry("c2")
		require.NoError(t, e.rdb.Expire(ctx, key2, 100*time.Second).Err())
		_, err = s.Leave(ctx, "c2")
		require.NoError(t, err)
		require.GreaterOrEqual(t, e.rdb.TTL(ctx, key2).Val(), min)
	})

	e.run(t, "counts redeems and redeem429 in per-second stats", func(t *testing.T) {
		e.setCfg(t, 1_000_000, func(c *store.WrCfg) { c.MaxActive = 1 })
		called(t, "c1", 1, 0, 0)
		e.putEntry(t, "c2", store.Entry{Seq: i64(1), Status: core.EntryWaiting})
		sec := e.redisSec(t)
		e.redeem(t, "c1", 1, "j1")
		e.redeem(t, "c2", 1, "j2")
		w, err := s.StatsWindow(ctx, sec-2, sec+2)
		require.NoError(t, err)
		require.EqualValues(t, 1, w["redeems"])
		require.EqualValues(t, 1, w["redeem429"])
		ttl := e.rdb.TTL(ctx, e.k.Stats(sec)).Val()
		// -2 = the key already rolled into another second's window; otherwise 1 h
		require.True(t, ttl == -2 || (ttl > 3500*time.Second && ttl <= 3600*time.Second), "ttl %v", ttl)
	})

	e.run(t, "Task 9 fix: meta reports a newly set firstTryAt and the ADMITTED to USED_UP flip", func(t *testing.T) {
		called(t, "c1", 1, 0, 5_000)
		require.NoError(t, e.rdb.HSet(ctx, e.k.Bucket1, "tokens", "0", "ts", fmt.Sprint(time.Now().UnixMilli()+60_000)).Err())
		rate := map[string]any{"reason": "RATE", "door": float64(1)} // valve 1 (the bucket), not a full checkout
		require.Equal(t, store.RedeemOutcome{Kind: store.RedeemError, Code: core.ErrBusy, Details: rate, FirstTryAt: i64(5_000)}, e.redeem(t, "c1", 1, "j1"))
		require.Equal(t, store.RedeemOutcome{Kind: store.RedeemError, Code: core.ErrBusy, Details: rate}, e.redeem(t, "c1", 1, "j1"))
		e.putEntry(t, "c2", store.Entry{Seq: i64(1), Status: core.EntryAdmitted, Jti: str("old"), AdmExp: i64(time.Now().UnixMilli() - 60_000), AdmJwt: str("jwt")})
		require.Equal(t, store.RedeemOutcome{Kind: store.RedeemError, Code: core.ErrTicketExpired, UsedUp: true}, e.redeem(t, "c2", 1, "x"))
	})

	// GO-API-124 F2: a valve-1 refusal puts the buyer at the door (ZSET scored by its last refusal); the reply
	// tells how many live buyers wait there (the retry hint), Counters.Door counts them for the stepper, and an
	// admission or an expired window takes the buyer out.
	e.run(t, "valve 1 refusal: the buyer is at the door; Counters.Door; reserve leaves it", func(t *testing.T) {
		e.setCfg(t, 1_000_000, func(c *store.WrCfg) { c.Rate, c.Burst, c.MaxActive = 0, 0, 100 })
		e.setServing(t, 10)
		e.addPassed(t, 0, 10)
		for i := int64(1); i <= 3; i++ {
			e.putEntry(t, fmt.Sprintf("c%d", i), store.Entry{Seq: i64(i), Status: core.EntryWaiting})
		}
		r1 := e.redeem(t, "c1", 1, "j1")
		errOf(core.ErrBusy, r1)
		require.Equal(t, map[string]any{"reason": "RATE", "door": float64(1)}, r1.Details)
		require.Equal(t, map[string]any{"reason": "RATE", "door": float64(2)}, e.redeem(t, "c2", 2, "j2").Details)
		require.Equal(t, map[string]any{"reason": "RATE", "door": float64(2)}, e.redeem(t, "c1", 1, "j1").Details, "a retry is not counted twice")
		c, err := s.Counters(ctx)
		require.NoError(t, err)
		require.EqualValues(t, 2, c.Door)
		// one who stopped retrying more than DoorLiveMs ago is not waiting any more
		require.NoError(t, e.rdb.ZAdd(ctx, e.k.Door, zm(time.Now().UnixMilli()-core.DoorLiveMs-1_000, "c3")).Err())
		c, _ = s.Counters(ctx)
		require.EqualValues(t, 2, c.Door)
		// admitted: out of the door
		e.patchCfg(t, "rate", "100", "burst", "10")
		require.NoError(t, e.rdb.Del(ctx, e.k.Bucket1).Err())
		require.Equal(t, store.RedeemReserved, e.redeem(t, "c1", 1, "j1").Kind)
		require.ElementsMatch(t, []string{"c2", "c3"}, e.rdb.ZRange(ctx, e.k.Door, 0, -1).Val())
		c, _ = s.Counters(ctx)
		require.EqualValues(t, 1, c.Door)
	})

	// Review round 1, item 6: a buyer refused because the checkout is full waits at the door too, and the door
	// size comes back so the hint can reflect it
	e.run(t, "checkout full: the buyer is at the door; the reply names the door; the door key expires", func(t *testing.T) {
		e.setCfg(t, 1_000_000, func(c *store.WrCfg) { c.MaxActive = 0 })
		called(t, "c1", 1, 0, 0)
		r := e.redeem(t, "c1", 1, "j1")
		errOf(core.ErrBusy, r)
		require.Equal(t, map[string]any{"reason": "CHECKOUT_FULL", "maxActive": float64(0), "door": float64(1)}, r.Details)
		require.Equal(t, []string{"c1"}, e.rdb.ZRange(ctx, e.k.Door, 0, -1).Val())
		ttl := e.rdb.PTTL(ctx, e.k.Door).Val()
		require.Greater(t, ttl, time.Duration(0), "the door expires once nobody is refused any more")
	})

	e.run(t, "valve 1 arrivals: the first try of a called number bumps stats arrivals once", func(t *testing.T) {
		e.setCfg(t, 1_000_000, func(c *store.WrCfg) { c.Rate, c.Burst, c.MaxActive = 0, 0, 100 })
		called(t, "c1", 1, 0, 0)
		sec := time.Now().Unix()
		e.redeem(t, "c1", 1, "j1")
		e.redeem(t, "c1", 1, "j1")
		w, err := s.StatsWindow(ctx, sec-2, sec+2)
		require.NoError(t, err)
		require.EqualValues(t, 1, w["arrivals"])
		require.EqualValues(t, 2, w["redeem429"])
	})

	e.run(t, "Task 9 fix: SettleAdmission swaps the reservation for the PG admission, only while it is current", func(t *testing.T) {
		called(t, "c1", 1, 0, 0)
		require.Equal(t, store.RedeemReserved, e.redeem(t, "c1", 1, "res").Kind)
		exp := time.Now().UnixMilli() + 500_000
		ok, err := s.SettleAdmission(ctx, "c1", "other", "pg", exp, "t")
		require.NoError(t, err)
		require.False(t, ok)
		ok, err = s.SettleAdmission(ctx, "c1", "res", "pg", exp, "t")
		require.NoError(t, err)
		require.True(t, ok)
		require.Equal(t, []string{"pg"}, zrange())
		en := e.getEntry(t, "c1")
		require.Equal(t, core.EntryAdmitted, en.Status)
		require.Equal(t, "pg", *en.Jti)
		require.Equal(t, exp, *en.AdmExp)
		require.Equal(t, "t", *en.AdmJwt)
		pa, err := s.PendingAdmission(ctx, "c1")
		require.NoError(t, err)
		require.Nil(t, pa)
		ok, err = s.CommitAdmission(ctx, "c1", "res", "x")
		require.NoError(t, err)
		require.False(t, ok)
	})

	e.run(t, "Task 9 fix 2: rollback after commit is a no-op (entry and active untouched)", func(t *testing.T) {
		called(t, "c1", 1, 0, 0)
		require.Equal(t, store.RedeemReserved, e.redeem(t, "c1", 1, "j1").Kind)
		ok, err := s.CommitAdmission(ctx, "c1", "j1", "jwt-1")
		require.NoError(t, err)
		require.True(t, ok)
		ok, err = s.RollbackAdmission(ctx, "c1", "j1")
		require.NoError(t, err)
		require.False(t, ok)
		require.Equal(t, []string{"j1"}, zrange())
		en := e.getEntry(t, "c1")
		require.Equal(t, core.EntryAdmitted, en.Status)
		require.Equal(t, "j1", *en.Jti)
		require.Equal(t, "jwt-1", *en.AdmJwt)
		// an uncommitted reservation still rolls back
		called(t, "c2", 1, 0, 0)
		e.redeem(t, "c2", 1, "j2")
		ok, err = s.RollbackAdmission(ctx, "c2", "j2")
		require.NoError(t, err)
		require.True(t, ok)
		require.Equal(t, []string{"j1"}, zrange())
	})

	e.run(t, "Task 9 fix 2: ReleaseReservation ends an uncommitted reservation and frees its slot", func(t *testing.T) {
		called(t, "c1", 1, 0, 0)
		e.redeem(t, "c1", 1, "j1")
		got, err := s.ReleaseReservation(ctx, "c1", "other", core.EntryUsedUp)
		require.NoError(t, err)
		require.Equal(t, core.EntryStatus(""), got)
		got, err = s.ReleaseReservation(ctx, "c1", "j1", core.EntryUsedUp)
		require.NoError(t, err)
		require.Equal(t, core.EntryUsedUp, got)
		require.Zero(t, e.rdb.ZCard(ctx, e.k.Active).Val())
		en := e.getEntry(t, "c1")
		require.Equal(t, core.EntryUsedUp, en.Status)
		require.EqualValues(t, 1, *en.Seq)
		require.Nil(t, en.Jti)
		require.Nil(t, en.AdmJwt)
		called(t, "c2", 1, 0, 0)
		e.redeem(t, "c2", 1, "j2")
		_, err = s.CommitAdmission(ctx, "c2", "j2", "jwt")
		require.NoError(t, err)
		got, err = s.ReleaseReservation(ctx, "c2", "j2", core.EntryRevoked)
		require.NoError(t, err)
		require.Equal(t, core.EntryStatus(""), got) // committed: untouched
		require.Equal(t, []string{"j2"}, zrange())
	})

	e.run(t, "S1: ReleaseReservation never turns REVOKED into USED_UP; it returns the status it applied", func(t *testing.T) {
		called(t, "c1", 1, 0, 0)
		e.redeem(t, "c1", 1, "j1")
		require.NoError(t, e.rdb.HSet(ctx, e.k.Entry("c1"), "status", "REVOKED").Err()) // revoked while the reservation was open
		got, err := s.ReleaseReservation(ctx, "c1", "j1", core.EntryUsedUp)
		require.NoError(t, err)
		require.Equal(t, core.EntryRevoked, got)
		require.Zero(t, e.rdb.ZCard(ctx, e.k.Active).Val())
		en := e.getEntry(t, "c1")
		require.Equal(t, core.EntryRevoked, en.Status)
		require.Nil(t, en.Jti)
		require.Nil(t, en.AdmJwt)
	})
}
