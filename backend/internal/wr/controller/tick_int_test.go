//go:build int

package controller

// Port of apps/queue/test/controller/tick.int.test.ts.

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"strconv"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/redis/go-redis/v9"
	"github.com/stretchr/testify/require"

	"github.com/dticket/backend/internal/wr/apihealth"
	"github.com/dticket/backend/internal/wr/core"
	"github.com/dticket/backend/internal/wr/pg"
	"github.com/dticket/backend/internal/wr/store"
)

func sec(ms int64) int64 { return ms / 1000 }

func i64p(v int64) *int64 { return &v }

func trans(from, to core.WrState) *[2]core.WrState { return &[2]core.WrState{from, to} }

func TestTick(t *testing.T) {
	e := startEnv(t)

	// ---------- state transitions by time (§4.2) ----------

	e.run(t, "transitions SCHEDULED→PREQUEUE at prequeueAt and triggers opening at opensAt", func(t *testing.T) {
		sid := e.insertSession(t, sessOver{State: "SCHEDULED"})
		hn := e.makeController(t, t0-15*minute-2_000)

		r := hn.tick(t)
		require.True(t, r.Leader)
		require.Equal(t, core.StateOff, r.State)
		require.Zero(t, r.Step)
		require.Nil(t, r.Transitioned)
		c := e.cfg(t)
		require.Equal(t, core.StateOff, c.State)
		require.Equal(t, sid, c.SessionID)
		require.EqualValues(t, 7, c.Epoch)
		require.EqualValues(t, 70, c.Rate)
		require.EqualValues(t, 140, c.Burst)
		require.EqualValues(t, 21_000, c.MaxActive)

		r = hn.ticks(t, 2) // reaches prequeueAt exactly
		require.Equal(t, trans(core.StateOff, core.StatePrequeue), r.Transitioned)
		require.Equal(t, core.StatePrequeue, e.cfg(t).State)
		require.Equal(t, "PREQUEUE", e.pgSessionState(t, sid))
		// PREQUEUE does not call numbers and does not run the active clock
		require.Nil(t, e.get(t, e.k.ActiveClock))

		hn.clock.set(t0 - 1)
		hn.tick(t)
		require.Equal(t, 0, hn.opening.Calls())

		hn.clock.set(t0)
		r = hn.tick(t)
		require.Equal(t, 1, hn.opening.Calls())
		require.True(t, r.OpeningTriggered)
		jctx, jc := hn.opening.last()
		require.Equal(t, "ctl-A", jc.LeaderID)
		require.NoError(t, jctx.Err())
		// the job seals and moves the state itself; the controller does not write OPENING first (W6)
		require.Equal(t, core.StatePrequeue, e.cfg(t).State)

		hn.ticks(t, 2) // job still running → not started again
		require.Equal(t, 1, hn.opening.Calls())

		hn.opening.settle(errors.New("boom"))
		until(t, 2*time.Second, func() bool {
			return hn.logs.has(slog.LevelError, `(?i)opening`) && !hn.c.openingInFlight.Load()
		})
		hn.ticks(t, 1) // still PREQUEUE after a failed run → retried
		require.Equal(t, 2, hn.opening.Calls())
	})

	e.run(t, "re-triggers the opening job when found in OPENING without one running (leader failover)", func(t *testing.T) {
		e.insertSession(t, sessOver{State: "OPENING"})
		hn := e.makeController(t, t0+1_000)
		hn.tick(t)
		require.Equal(t, core.StateOpening, e.cfg(t).State)
		require.Equal(t, 1, hn.opening.Calls())
		require.Nil(t, e.get(t, e.k.Serving))
	})

	e.run(t, "ACTIVE→DRAINING at closesAt; DRAINING→ENDED when serving>=issued and active empty", func(t *testing.T) {
		sid := e.insertSession(t, sessOver{State: "ACTIVE", ClosesAt: i64p(t0 + minute)})
		e.setIssued(t, 100)
		hn := e.makeController(t, t0+30_000)
		require.Equal(t, core.StateActive, hn.tick(t).State)

		hn.clock.set(t0 + minute)
		r := hn.tick(t)
		require.Equal(t, trans(core.StateActive, core.StateDraining), r.Transitioned)
		require.Equal(t, core.StateDraining, e.cfg(t).State)
		require.Equal(t, "DRAINING", e.pgSessionState(t, sid))

		s := e.redisSec(t)
		require.NoError(t, e.rdb.ZAdd(bg, e.k.Active, redis.Z{Score: float64((s + 600) * 1000), Member: "jti-live"}).Err())
		hn.ticks(t, 3)
		require.Equal(t, "100", *e.get(t, e.k.Serving))
		require.Equal(t, core.StateDraining, e.cfg(t).State) // somebody is still in checkout

		require.NoError(t, e.rdb.Del(bg, e.k.Active).Err())
		end := hn.ticks(t, 1)
		require.Equal(t, trans(core.StateDraining, core.StateOff), end.Transitioned)
		require.Equal(t, core.StateOff, e.cfg(t).State)
		require.Equal(t, "ENDED", e.pgSessionState(t, sid))
		live, err := e.repo.LiveSession(bg, "main")
		require.NoError(t, err)
		require.Nil(t, live)
	})

	// An event gate (closes_at NULL) never ends by itself: not as time passes, not across a controller restart,
	// not when Redis lost its state; only an admin / event write of PG ENDED ends it.
	e.run(t, "closes_at NULL: the session stays ACTIVE across ticks, a controller restart and a Redis loss", func(t *testing.T) {
		sid := e.insertSession(t, sessOver{State: "ACTIVE"})
		e.setIssued(t, 10)
		hn := e.makeController(t, t0+30_000)
		require.Equal(t, core.StateActive, hn.tick(t).State)
		hn.clock.set(t0 + 400*24*60*minute) // more than a year later
		hn.ticks(t, 10)
		require.Equal(t, core.StateActive, e.cfg(t).State)
		require.Equal(t, "ACTIVE", e.pgSessionState(t, sid))

		restarted := e.makeController(t, t0+400*24*60*minute)
		restarted.ticks(t, 10)
		require.Equal(t, core.StateActive, e.cfg(t).State)
		require.Equal(t, "ACTIVE", e.pgSessionState(t, sid))

		require.NoError(t, e.rdb.FlushDB(bg).Err()) // Redis lost everything, boot key included
		again := e.makeController(t, t0+401*24*60*minute)
		again.ticks(t, 10)
		require.Equal(t, "ACTIVE", e.pgSessionState(t, sid), "PG is never ended by a restart or a Redis loss")
		live, err := e.repo.LiveSession(bg, "main")
		require.NoError(t, err)
		require.NotNil(t, live)
	})

	e.run(t, "PAUSED→DRAINING at closesAt", func(t *testing.T) {
		e.insertSession(t, sessOver{State: "PAUSED", ClosesAt: i64p(t0 + minute)})
		hn := e.makeController(t, t0+minute)
		require.Equal(t, trans(core.StatePaused, core.StateDraining), hn.tick(t).Transitioned)
	})

	// ---------- advance (§6.1 steps 4, 7, 10; §6.3) ----------

	e.run(t, "advances serving by computeStep and records passed + serving_log", func(t *testing.T) {
		sid := e.insertSession(t, sessOver{State: "ACTIVE"})
		e.setIssued(t, 1_000)
		hn := e.makeController(t, t0+10_000)
		// first 60 s after open: ratio 0.8 → ceil(70 / 0.8) = 88
		r1 := hn.tick(t)
		require.Equal(t, TickReport{Leader: true, State: core.StateActive, Step: 88, Serving: 88, Issued: 1_000, BrakeFactor: 1}, r1)
		r2 := hn.ticks(t, 1)
		require.EqualValues(t, 88, r2.Step)
		require.EqualValues(t, 176, r2.Serving)

		passed, err := e.rdb.ZRangeWithScores(bg, e.k.Passed, 0, -1).Result()
		require.NoError(t, err)
		require.Equal(t, []redis.Z{{Score: 88, Member: "0000000000001000"}, {Score: 176, Member: "0000000000002000"}}, passed)
		rows, err := e.pool.Query(bg,
			`SELECT active_clock_ms, serving, issued FROM waiting_room_serving_log WHERE session_id=$1 ORDER BY 1`, sid)
		require.NoError(t, err)
		var got [][3]int64
		for rows.Next() {
			var a [3]int64
			require.NoError(t, rows.Scan(&a[0], &a[1], &a[2]))
			got = append(got, a)
		}
		require.Equal(t, [][3]int64{{1_000, 88, 1_000}, {2_000, 176, 1_000}}, got)
	})

	e.run(t, "uses the show-up ratio (t−120..t−20) and the door as backlog on the injected clock (F2)", func(t *testing.T) {
		e.insertSession(t, sessOver{State: "ACTIVE"})
		e.setIssued(t, 100_000)
		now := t0 + 300_000
		ts := sec(now)
		// ratio window: 1000 called / 500 came (arrivals; redeems capped by valve 1 do not count) → 0.5
		// → step = ceil(70 / 0.5) = 140
		require.NoError(t, e.rdb.HSet(bg, e.k.Stats(ts-100), "called", "1000", "redeems", "100", "arrivals", "500").Err())
		hn := e.makeController(t, now)
		require.EqualValues(t, 140, hn.tick(t).Step)

		// the door: 351 live refused buyers > 70 × DoorSeconds (5) → step 0
		rs := e.redisSec(t)
		for i := range 351 {
			require.NoError(t, e.rdb.ZAdd(bg, e.k.Door, redis.Z{Score: float64(rs * 1000), Member: "d" + strconv.Itoa(i)}).Err())
		}
		hn.clock.set(now)
		require.EqualValues(t, 0, hn.tick(t).Step)
	})

	e.run(t, "does not call numbers when active ≥ 90% of maxActive", func(t *testing.T) {
		e.insertSession(t, sessOver{State: "ACTIVE", MaxActive: ip(10)})
		e.setIssued(t, 1_000)
		s := e.redisSec(t)
		for i := range 9 {
			require.NoError(t, e.rdb.ZAdd(bg, e.k.Active, redis.Z{Score: float64((s + 600) * 1000), Member: "j" + strconv.Itoa(i)}).Err())
		}
		hn := e.makeController(t, t0+10_000)
		require.EqualValues(t, 0, hn.tick(t).Step)
	})

	// GO-API-124 F8 (stress R3): admissions that never buy hold a place only until their expiry (admissionTtlS);
	// once expired they no longer count, so the stepper calls again without waiting for a prune.
	e.run(t, "expired idle admissions do not stop the stepper (F8)", func(t *testing.T) {
		e.insertSession(t, sessOver{State: "ACTIVE", MaxActive: ip(10)})
		e.setIssued(t, 1_000)
		s := e.redisSec(t)
		for i := range 9 {
			require.NoError(t, e.rdb.ZAdd(bg, e.k.Active, redis.Z{Score: float64((s - 1) * 1000), Member: "idle" + strconv.Itoa(i)}).Err())
		}
		hn := e.makeController(t, t0+10_000)
		require.Greater(t, hn.tick(t).Step, int64(0))
	})

	e.run(t, "does not advance in PAUSED; activeClock frozen in hardPause", func(t *testing.T) {
		sid := e.insertSession(t, sessOver{State: "ACTIVE"})
		e.setIssued(t, 1_000)
		hn := e.makeController(t, t0+10_000)
		hn.tick(t)
		require.Equal(t, "88", *e.get(t, e.k.Serving))

		// admin pause (PG only; the sync applies it)
		_, err := e.pool.Exec(bg, `UPDATE waiting_room_session SET state = 'PAUSED', updated_at = clock_timestamp() WHERE id = $1`, sid)
		require.NoError(t, err)
		p := hn.ticks(t, 2)
		require.Equal(t, core.StatePaused, p.State)
		require.EqualValues(t, 0, p.Step)
		require.EqualValues(t, 88, p.Serving)
		require.Equal(t, "3000", *e.get(t, e.k.ActiveClock)) // window keeps running in PAUSED

		require.NoError(t, e.repo.SetHardPause(bg, sid, true))
		hp := hn.ticks(t, 3)
		require.Equal(t, core.StatePaused, hp.State)
		require.EqualValues(t, 0, hp.Step)
		require.EqualValues(t, 88, hp.Serving)
		require.True(t, e.cfg(t).HardPause)
		require.Equal(t, "3000", *e.get(t, e.k.ActiveClock))
	})

	e.run(t, "hardPause in ACTIVE: no numbers called and activeClock frozen", func(t *testing.T) {
		e.insertSession(t, sessOver{State: "ACTIVE", HardPause: true})
		e.setIssued(t, 1_000)
		hn := e.makeController(t, t0+10_000)
		r := hn.ticks(t, 2)
		require.Equal(t, core.StateActive, r.State)
		require.EqualValues(t, 0, r.Step)
		require.EqualValues(t, 0, r.Serving)
		if v := e.get(t, e.k.ActiveClock); v != nil {
			require.Equal(t, "0", *v)
		}
	})

	e.run(t, "prunes expired members of active (§6.1 step 6)", func(t *testing.T) {
		e.insertSession(t, sessOver{State: "ACTIVE"})
		s := e.redisSec(t)
		require.NoError(t, e.rdb.ZAdd(bg, e.k.Active,
			redis.Z{Score: float64((s - 10) * 1000), Member: "gone"}, redis.Z{Score: float64((s + 600) * 1000), Member: "live"}).Err())
		hn := e.makeController(t, t0+10_000)
		hn.tick(t)
		m, err := e.rdb.ZRange(bg, e.k.Active, 0, -1).Result()
		require.NoError(t, err)
		require.Equal(t, []string{"live"}, m)
	})

	e.run(t, "advancePerSec is the mean actual step over the last 30 ticks", func(t *testing.T) {
		e.insertSession(t, sessOver{State: "ACTIVE"})
		e.setIssued(t, 200) // 88 + 88 + 24, then 0
		hn := e.makeController(t, t0+10_000)
		hn.tick(t)
		hn.ticks(t, 3)
		require.Equal(t, 50.0, hn.c.AdvancePerSec()) // (88 + 88 + 24 + 0) / 4
		hn.ticks(t, 40)
		require.Equal(t, 0.0, hn.c.AdvancePerSec())
	})

	// ---------- version sync (§6.1 step 3) ----------

	e.run(t, "rewrites cfg from a newer PG session row, keeping state/brakeFactor/gen/epoch from Redis", func(t *testing.T) {
		sid := e.insertSession(t, sessOver{State: "ACTIVE"})
		hn := e.makeController(t, t0+10_000)
		hn.tick(t)
		e.patchCfg(t, "state", "PAUSED", "gen", "4", "brakeFactor", "0.5", "epoch", "7")
		_, err := e.pool.Exec(bg, `UPDATE waiting_room_session SET state = 'PAUSED', rate = 100, message_vi = 'xin chào', burst = 500,
        updated_at = now() + interval '1 second' WHERE id = $1`, sid)
		require.NoError(t, err)
		hn.ticks(t, 1)
		c := e.cfg(t)
		require.Equal(t, core.StatePaused, c.State)
		require.EqualValues(t, 4, c.Gen)
		require.Equal(t, 0.5, c.BrakeFactor)
		require.EqualValues(t, 100, c.Rate)
		require.EqualValues(t, 500, c.Burst)
		require.EqualValues(t, 30_000, c.MaxActive)
		require.Equal(t, "xin chào", *c.MessageVi)
		var upd time.Time
		require.NoError(t, e.pool.QueryRow(bg, `SELECT updated_at FROM waiting_room_session WHERE id = $1`, sid).Scan(&upd))
		require.Equal(t, upd.UnixMilli(), c.Version)
	})

	// ---------- recovery (§6.1 step 2) ----------

	e.run(t, "runs recovery and skips the rest of the tick when needed", func(t *testing.T) {
		e.insertSession(t, sessOver{State: "ACTIVE"})
		e.setIssued(t, 1_000)
		hn := e.makeController(t, t0+10_000)
		hn.recovery.need.Store(true)
		require.NoError(t, e.rdb.Del(bg, e.k.Boot).Err())
		r := hn.tick(t)
		require.True(t, r.Recovering)
		until(t, 2*time.Second, func() bool { runs, _, _ := hn.recovery.snapshot(); return len(runs) > 0 })
		runs, _, jc := hn.recovery.snapshot()
		require.Equal(t, []RecoveryReason{RecoveryBootMissing}, runs)
		require.Equal(t, "ctl-A", jc.LeaderID)
		require.Nil(t, e.get(t, e.k.Serving))
		c, err := e.st.ReadCfg(bg)
		require.NoError(t, err)
		require.Nil(t, c)
	})

	// ---------- ceiling (§5.5) ----------

	e.run(t, "raises ceiling in PG before Redis when headroom < 25000", func(t *testing.T) {
		sid := e.insertSession(t, sessOver{State: "ACTIVE"})
		e.setIssued(t, 10_000)
		e.setCeiling(t, 30_000)
		hn := e.makeController(t, t0+10_000)
		hn.tick(t)
		require.Equal(t, [][2]any{{sid, int64(60_000)}}, e.srp.ceilingArgs)
		require.Equal(t, [][2]any{{"ctl-A", int64(60_000)}}, e.sst.ceilingArgs)
		// PG first
		require.GreaterOrEqual(t, e.log.idx("repo.RaiseCeiling"), 0)
		require.Less(t, e.log.idx("repo.RaiseCeiling"), e.log.idx("store.SetCeiling"))
		var ceil int64
		require.NoError(t, e.pool.QueryRow(bg, `SELECT issued_ceiling FROM waiting_room_session WHERE id = $1`, sid).Scan(&ceil))
		require.EqualValues(t, 60_000, ceil)
		require.Equal(t, "60000", *e.get(t, e.k.Ceiling))

		hn.ticks(t, 1) // headroom 60k − 10k ≥ 25k: nothing to do
		require.Equal(t, 1, e.srp.count("RaiseCeiling"))
	})

	e.run(t, "does not touch the Redis ceiling when the PG write fails", func(t *testing.T) {
		e.insertSession(t, sessOver{State: "ACTIVE"})
		e.setIssued(t, 10_000)
		e.setCeiling(t, 30_000)
		e.srp.fail(-1, "RaiseCeiling")
		hn := e.makeController(t, t0+10_000)
		hn.tick(t)
		require.Equal(t, 0, e.sst.count("SetCeiling"))
		require.Equal(t, "30000", *e.get(t, e.k.Ceiling))
	})

	// ---------- brake (§6.4) ----------

	e.run(t, "brake: api5xx 3% (under the trip rate) keeps 1; 30% slows ×0.7 per evaluation, never 0 (F1)", func(t *testing.T) {
		e.insertSession(t, sessOver{State: "ACTIVE"})
		e.setIssued(t, 100_000)
		hn := e.makeController(t, t0+10_000)
		health := func(pct float64) {
			hn.metrics.Set(core.Health{Api5xxPct: pct, HoldP95Ms: 100, PgCpu: 10, Ts: hn.clock.t()})
		}
		health(3)
		for range 4 {
			require.Equal(t, 1.0, hn.tick(t).BrakeFactor)
			hn.clock.add(1_000)
			health(3)
		}
		require.Equal(t, 1.0, hn.tick(t).BrakeFactor, "3 %: under core.TripPct, the old rule stopped here")
		var r TickReport
		for range 40 {
			hn.clock.add(1_000)
			health(30)
			r = hn.tick(t)
			require.Greater(t, r.BrakeFactor, 0.0, "30 %% never stops the queue")
		}
		require.Equal(t, 0.2, r.BrakeFactor)
		require.Greater(t, r.Step, int64(0))
	})

	// B2 (chaos CH-09): the api reports its own health (apihealth); a dead api stops reporting
	apiReport := func(t *testing.T, ts int64, total, err5xx int64) {
		t.Helper()
		v := fmt.Sprintf(`{"ts":%d,"total":%d,"err5xx":%d,"p95Ms":50}`, ts, total, err5xx)
		require.NoError(t, e.rdb.HSet(bg, e.k.ApiHealth, "api-1", v).Err())
	}
	apiReader := func(d *Deps) { d.Metrics = apihealth.NewReader(apihealth.ReaderOptions{Redis: e.rdb, Now: d.Clock}) }
	fiveTicks := func(t *testing.T, hn *harness) TickReport {
		t.Helper()
		for range 4 {
			hn.tick(t)
			hn.clock.add(1_000)
		}
		return hn.tick(t)
	}
	e.run(t, "brake: every api pod silent for 10 s (api down) → brakeFactor 0", func(t *testing.T) {
		e.insertSession(t, sessOver{State: "ACTIVE"})
		e.setIssued(t, 100_000)
		hn := e.makeController(t, t0+10_000, apiReader)
		apiReport(t, t0+10_000, 10, 0)
		require.Equal(t, 1.0, fiveTicks(t, hn).BrakeFactor, "1st evaluation: the api reported just now")
		hn.clock.add(1_000)
		require.Equal(t, 1.0, fiveTicks(t, hn).BrakeFactor, "silent 5 s")
		hn.clock.add(1_000)
		require.Equal(t, 1.0, fiveTicks(t, hn).BrakeFactor, "silent 10 s")
		hn.clock.add(1_000)
		require.Equal(t, 0.0, fiveTicks(t, hn).BrakeFactor, "silent 15 s: the api is down")
		require.Equal(t, 0.0, e.cfg(t).BrakeFactor)
	})
	e.run(t, "brake: the api reports 5xx ≥ 20 % of ≥ 20 requests → ×0.7; a healthy report keeps 1 (F1)", func(t *testing.T) {
		e.insertSession(t, sessOver{State: "ACTIVE"})
		e.setIssued(t, 100_000)
		hn := e.makeController(t, t0+10_000, apiReader)
		apiReport(t, t0+10_000, 100, 3)
		require.Equal(t, 1.0, fiveTicks(t, hn).BrakeFactor, "3 %: healthy")
		apiReport(t, hn.clock.t(), 19, 10)
		hn.clock.add(1_000)
		require.Equal(t, 1.0, fiveTicks(t, hn).BrakeFactor, "10 errors of 19: below the minimum sample, hold")
		apiReport(t, hn.clock.t(), 100, 25)
		hn.clock.add(1_000)
		require.Equal(t, 0.7, fiveTicks(t, hn).BrakeFactor)
	})
	e.run(t, "brake: no api ever reported (a stack without an api) → hold at 1", func(t *testing.T) {
		e.insertSession(t, sessOver{State: "ACTIVE"})
		e.setIssued(t, 100_000)
		hn := e.makeController(t, t0+10_000, apiReader)
		require.Equal(t, 1.0, fiveTicks(t, hn).BrakeFactor)
		hn.clock.add(60_000)
		require.Equal(t, 1.0, fiveTicks(t, hn).BrakeFactor)
	})

	e.run(t, "autoBrake=false skips the brake and keeps the factor at 1", func(t *testing.T) {
		f := false
		e.insertSession(t, sessOver{State: "ACTIVE", AutoBrake: &f})
		e.setIssued(t, 100_000)
		hn := e.makeController(t, t0+10_000)
		hn.metrics.Set(core.Health{Api5xxPct: 50, HoldP95Ms: 100, PgCpu: 10, Ts: t0 + 20_000})
		r := hn.ticks(t, 10)
		require.Equal(t, 1.0, r.BrakeFactor)
		require.Greater(t, r.Step, int64(0))
		require.Equal(t, 1.0, e.cfg(t).BrakeFactor)
	})

	// ---------- holdsUsed sync (§9.1) ----------

	e.run(t, "syncs holdsUsed to PG every 5 ticks", func(t *testing.T) {
		sid := e.insertSession(t, sessOver{State: "ACTIVE"})
		admit := func(holdsUsed int) (string, string) {
			jti, cid := uuid.NewString(), uuid.NewString()
			require.NoError(t, e.repo.InsertAdmission(bg, pg.AdmissionRow{
				JTI: jti, SessionID: sid, CustomerID: cid, Seq: 1, KID: "k1", Token: "t", RedeemedAt: time.UnixMilli(t0),
				ExpiresAt: time.UnixMilli(t0 + 15*minute), HoldsUsed: holdsUsed,
			}))
			return jti, cid
		}
		aJ, aC := admit(0)
		bJ, bC := admit(1)
		sJ, sC := admit(0)
		e.putEntry(t, aC, store.Entry{Status: core.EntryAdmitted, Jti: &aJ, HoldsUsed: 2})
		e.putEntry(t, bC, store.Entry{Status: core.EntryAdmitted, Jti: &bJ, HoldsUsed: 1})
		newer := uuid.NewString()
		e.putEntry(t, sC, store.Entry{Status: core.EntryAdmitted, Jti: &newer, HoldsUsed: 5}) // newer admission
		holds := func(jti string) int {
			var n int
			require.NoError(t, e.pool.QueryRow(bg, `SELECT holds_used FROM waiting_room_admission WHERE jti=$1`, jti).Scan(&n))
			return n
		}

		hn := e.makeController(t, t0+10_000)
		hn.tick(t)
		hn.ticks(t, 3)
		require.Equal(t, 0, holds(aJ))
		hn.ticks(t, 1) // 5th tick
		require.Equal(t, 1, e.srp.count("SyncHoldsUsed"))
		require.Equal(t, [][]pg.HoldsUsed{{{JTI: aJ, HoldsUsed: 2}}}, e.srp.syncArgs)
		require.Equal(t, 2, holds(aJ))
		require.Equal(t, 0, holds(sJ))
	})

	// ---------- PG outage (§9.2) ----------

	pgDownMethods := []string{"LiveSession", "AppendServingLog", "RaiseCeiling", "UpdateSessionState", "SyncHoldsUsed",
		"Audit", "LatestServing"}

	e.run(t, "PG unwritable for 30s → hardPause set automatically and audited", func(t *testing.T) {
		sid := e.insertSession(t, sessOver{State: "ACTIVE"})
		e.setIssued(t, 100_000)
		hn := e.makeController(t, t0+10_000)
		hn.tick(t)

		e.srp.fail(-1, pgDownMethods...)
		hn.ticks(t, 30) // failures at +1s..+30s → streak 29 s
		require.False(t, e.cfg(t).HardPause)
		r := hn.ticks(t, 1) // streak reaches 30 s
		require.True(t, r.HardPause)
		require.True(t, e.cfg(t).HardPause)
		at := hn.c.AutoHardPausedAt()
		require.NotNil(t, at)
		require.Less(t, abs64(*at-time.Now().UnixMilli()), int64(5_000)) // Redis TIME
		serving := r.Serving
		require.Equal(t, serving, hn.ticks(t, 2).Serving) // no numbers called while hard-paused

		e.srp.reset()
		hn.ticks(t, 1) // PG back: audit flushed, pause persisted in PG
		var target string
		var reason string
		require.NoError(t, e.pool.QueryRow(bg,
			`SELECT target, details->>'reason' FROM audit_log WHERE action = 'WR_AUTO_HARD_PAUSE'`).Scan(&target, &reason))
		require.Equal(t, 1, e.auditCount(t, "WR_AUTO_HARD_PAUSE"))
		require.Equal(t, sid, target)
		require.Equal(t, "PG_UNWRITABLE", reason)
		require.True(t, e.pgHardPause(t, sid))

		hn.ticks(t, 3) // never auto-cleared, audited once
		require.True(t, e.cfg(t).HardPause)
		require.Equal(t, 1, e.auditCount(t, ""))

		// PG hard_pause=false alone (newer updated_at) is not a resume: the auto-pause stays
		require.NoError(t, e.repo.SetHardPause(bg, sid, false))
		hn.ticks(t, 1)
		require.True(t, e.cfg(t).HardPause)
		// an admin resume (hard_pause_cleared_at after the pause) is honoured
		_, err := e.pool.Exec(bg,
			`UPDATE waiting_room_session SET hard_pause_cleared_at = $2, updated_at = clock_timestamp() WHERE id = $1`,
			sid, time.Now().Add(time.Second))
		require.NoError(t, err)
		hn.ticks(t, 1)
		require.False(t, e.cfg(t).HardPause)
	})

	e.run(t, "a short PG blip does not pause", func(t *testing.T) {
		e.insertSession(t, sessOver{State: "ACTIVE"})
		e.setIssued(t, 100_000)
		hn := e.makeController(t, t0+10_000)
		hn.tick(t)
		e.srp.fail(-1, "AppendServingLog")
		hn.ticks(t, 20)
		e.srp.fail(0, "AppendServingLog")
		hn.ticks(t, 1)
		e.srp.fail(-1, "AppendServingLog")
		hn.ticks(t, 20)
		require.False(t, e.cfg(t).HardPause)
	})

	// ---------- concurrent cfg writers (fix round 1, Important #1) ----------

	e.run(t, "a seal landing between readCfg and the brake write is not reverted", func(t *testing.T) {
		e.insertSession(t, sessOver{State: "PREQUEUE"})
		var hn *harness
		hn = e.makeController(t, t0-minute, func(d *Deps) { // before opensAt: the controller itself does not trigger the job
			d.Metrics = metricsFunc(func(ctx context.Context) (*core.Health, error) {
				if _, err := e.st.SealPrequeue(ctx, "ctl-A"); err != nil { // the opening job, mid-tick
					return nil, err
				}
				return &core.Health{Api5xxPct: 100, Down: true, HoldP95Ms: 100, PgCpu: 10, Ts: hn.clock.t()}, nil
			})
		})
		hn.tick(t)
		require.Equal(t, core.StatePrequeue, e.cfg(t).State)
		_, err := e.st.Join(bg, "pre-1", nil) // needs the seeded cfg
		require.NoError(t, err)
		hn.ticks(t, 4) // 5th tick: brake evaluation after the seal
		c := e.cfg(t)
		require.Equal(t, core.StateOpening, c.State)
		require.Equal(t, 0.0, c.BrakeFactor)
		m, err := e.rdb.SMembers(bg, e.k.PreSnap).Result()
		require.NoError(t, err)
		require.Equal(t, []string{"pre-1"}, m)
	})

	e.run(t, "ACTIVE (+gen) landing between readCfg and the sync write is kept", func(t *testing.T) {
		sid := e.insertSession(t, sessOver{State: "OPENING"})
		hn := e.makeController(t, t0+1_000)
		hn.tick(t)
		c := e.cfg(t)
		require.Equal(t, core.StateOpening, c.State)
		require.EqualValues(t, 0, c.Gen)
		_, err := e.pool.Exec(bg,
			`UPDATE waiting_room_session SET message_vi = 'mới', updated_at = now() + interval '1 second' WHERE id = $1`, sid)
		require.NoError(t, err)
		e.sst.onReadCfg(1, func(orig func() (*store.WrCfg, error)) (*store.WrCfg, error) {
			snap, err := orig()
			require.NoError(t, e.rdb.HSet(bg, e.k.Cfg, "state", "ACTIVE", "gen", "1").Err()) // the opening job finishing
			return snap, err
		})
		hn.ticks(t, 1)
		c = e.cfg(t)
		require.Equal(t, core.StateActive, c.State)
		require.EqualValues(t, 1, c.Gen)
		require.Equal(t, "mới", *c.MessageVi)
	})

	e.run(t, "a time-based transition is a CAS: a concurrent state change wins", func(t *testing.T) {
		sid := e.insertSession(t, sessOver{State: "ACTIVE", ClosesAt: i64p(t0 + minute)})
		hn := e.makeController(t, t0+30_000)
		hn.tick(t)
		e.sst.onCounters(1, func(orig func() (store.Counters, error)) (store.Counters, error) {
			// admin pause landing mid-tick (PG, then the CAS of another tick/instance)
			_, err := e.pool.Exec(bg, `UPDATE waiting_room_session SET state = 'PAUSED' WHERE id = $1`, sid)
			require.NoError(t, err)
			require.NoError(t, e.rdb.HSet(bg, e.k.Cfg, "state", "PAUSED").Err())
			return orig()
		})
		hn.clock.set(t0 + minute)
		r := hn.tick(t)
		require.Nil(t, r.Transitioned)
		require.Equal(t, core.StatePaused, e.cfg(t).State)
		require.Equal(t, "PAUSED", e.pgSessionState(t, sid))
		// next tick sees PAUSED past closesAt and drains normally
		require.Equal(t, trans(core.StatePaused, core.StateDraining), hn.ticks(t, 1).Transitioned)
	})

	// ---------- PG state catch-up (fix round 1, Minor #3) ----------

	e.run(t, "re-writes PG when Redis already made a forward transition the PG write missed", func(t *testing.T) {
		sid := e.insertSession(t, sessOver{State: "ACTIVE", ClosesAt: i64p(t0 + minute)})
		e.setIssued(t, 100)
		s := e.redisSec(t)
		require.NoError(t, e.rdb.ZAdd(bg, e.k.Active, redis.Z{Score: float64((s + 600) * 1000), Member: "jti-live"}).Err()) // keeps DRAINING open
		hn := e.makeController(t, t0+minute)
		e.srp.fail(1, "UpdateSessionState")
		require.Equal(t, trans(core.StateActive, core.StateDraining), hn.tick(t).Transitioned)
		require.Equal(t, "ACTIVE", e.pgSessionState(t, sid))
		hn.ticks(t, 1)
		require.Equal(t, "DRAINING", e.pgSessionState(t, sid))

		// DRAINING→ENDED with a failed PG write: the live session (still DRAINING in PG) is ended next tick
		require.Equal(t, "100", *e.get(t, e.k.Serving))
		require.NoError(t, e.rdb.Del(bg, e.k.Active).Err())
		e.srp.fail(1, "UpdateSessionState")
		require.Equal(t, trans(core.StateDraining, core.StateOff), hn.ticks(t, 1).Transitioned)
		require.Equal(t, "DRAINING", e.pgSessionState(t, sid))
		hn.ticks(t, 1)
		require.Equal(t, "ENDED", e.pgSessionState(t, sid))
	})

	e.run(t, "a former leader drops its pending auto-pause instead of writing PG later", func(t *testing.T) {
		sid := e.insertSession(t, sessOver{State: "ACTIVE"})
		e.setIssued(t, 100_000)
		hn := e.makeController(t, t0+10_000)
		hn.tick(t)
		e.srp.fail(-1, "LiveSession", "AppendServingLog", "RaiseCeiling", "SyncHoldsUsed", "Audit")
		hn.ticks(t, 31)
		require.True(t, e.cfg(t).HardPause)
		require.NoError(t, e.rdb.Set(bg, e.k.Leader, "ctl-B", 60*time.Second).Err()) // lost leadership
		require.False(t, hn.ticks(t, 1).Leader)
		e.srp.reset()
		require.NoError(t, e.rdb.Del(bg, e.k.Leader).Err())
		hn.ticks(t, 2) // leader again, PG back
		require.Equal(t, 0, e.auditCount(t, ""))
		require.False(t, e.pgHardPause(t, sid))
	})

	// ---------- Task 8: gap skip and new-session reset ----------

	e.run(t, "§6.3: N inside the recovery gap jumps to its end in one tick, uncounted; gap then removed", func(t *testing.T) {
		e.insertSession(t, sessOver{State: "ACTIVE"})
		e.setIssued(t, 60_000)
		e.setServing(t, 30)
		require.NoError(t, e.rdb.ZAdd(bg, e.k.Gap, redis.Z{Score: 31, Member: "31:50030"}).Err())
		hn := e.makeController(t, t0+10_000)
		r := hn.tick(t)
		require.EqualValues(t, 50_000, r.Step)
		require.EqualValues(t, 50_030, r.Serving)
		n, err := e.rdb.Exists(bg, e.k.Gap).Result()
		require.NoError(t, err)
		require.Zero(t, n)
		called := e.rdb.HGet(bg, e.k.Stats(sec(t0+10_000)), "called").Val()
		require.Contains(t, []string{"", "0"}, called)  // gap numbers are nobody
		require.EqualValues(t, 88, hn.ticks(t, 1).Step) // back to the normal step
	})

	e.run(t, "a new session in PG resets every key of the old one (no epoch on keys), keeping the leader", func(t *testing.T) {
		old := e.insertSession(t, sessOver{State: "ACTIVE", Epoch: 7})
		e.setIssued(t, 500)
		hn := e.makeController(t, t0+10_000)
		hn.tick(t)
		e.putEntry(t, "old-cid", store.Entry{Seq: i64p(3)})
		_, err := e.pool.Exec(bg, `UPDATE waiting_room_session SET state='ENDED' WHERE id=$1`, old)
		require.NoError(t, err)
		sid := e.insertSession(t, sessOver{State: "SCHEDULED", Epoch: 8, PrequeueAt: i64p(t0 + 60*minute), OpensAt: i64p(t0 + 75*minute)})
		bootBefore := e.get(t, e.k.Boot)
		r := hn.ticks(t, 1)
		require.True(t, r.Leader)
		require.Equal(t, core.StateOff, r.State)
		require.EqualValues(t, 0, r.Issued)
		c := e.cfg(t)
		require.Equal(t, sid, c.SessionID)
		require.EqualValues(t, 8, c.Epoch)
		require.Equal(t, core.StateOff, c.State)
		en, err := e.st.GetEntry(bg, "old-cid")
		require.NoError(t, err)
		require.Nil(t, en)
		require.Equal(t, "ctl-A", *e.get(t, e.k.Leader))
		require.NotEqual(t, *bootBefore, *e.get(t, e.k.Boot))
	})
}

type metricsFunc func(ctx context.Context) (*core.Health, error)

func (f metricsFunc) Read(ctx context.Context) (*core.Health, error) { return f(ctx) }

func abs64(v int64) int64 {
	if v < 0 {
		return -v
	}
	return v
}
