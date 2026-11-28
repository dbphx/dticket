//go:build int

package controller

// Port of apps/queue/test/controller/recovery.int.test.ts (spec 06 §9.1: recovery after Redis data loss or
// failover, W11, W12, Review#2).

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/redis/go-redis/v9"
	"github.com/stretchr/testify/require"

	"github.com/dticket/backend/internal/wr/adapters"
	"github.com/dticket/backend/internal/wr/core"
	"github.com/dticket/backend/internal/wr/pg"
	"github.com/dticket/backend/internal/wr/store"
)

var staff = uuid.NewString()

func (r jobSet) needed(t *testing.T) bool {
	t.Helper()
	ok, err := r.recovery.NeededLive(bg)
	require.NoError(t, err)
	return ok
}

func TestRecovery(t *testing.T) {
	e := startEnv(t)

	// ---------- needed() (§9.1 detection) ----------

	e.run(t, "needed: false without a live session, even with boot missing", func(t *testing.T) {
		require.NoError(t, e.rdb.Del(bg, e.k.Boot).Err())
		require.False(t, e.jobs().needed(t))
	})

	e.run(t, "needed: boot missing / issued regressed / failover event / stuck in RECOVERING", func(t *testing.T) {
		sid := e.insertSession(t, sessOver{State: "ACTIVE"})
		e.seedRedis(t, sid, core.StateActive, 3)
		e.setIssued(t, 100)
		j := e.jobs()
		require.False(t, j.needed(t))

		require.NoError(t, e.rdb.Del(bg, e.k.Boot).Err())
		require.True(t, j.needed(t))
		require.NoError(t, e.rdb.Set(bg, e.k.Boot, "b", 0).Err())

		require.NoError(t, e.repo.AppendServingLog(bg, pg.ServingLogRow{SessionID: sid, ActiveClockMs: 5_000, Serving: 50, Issued: 120}))
		require.True(t, j.needed(t))
		e.setIssued(t, 120)
		require.False(t, j.needed(t))

		j.sink.OnEvent(adapters.RedisEvent{Type: "FAILOVER", At: time.Now().UnixMilli()})
		require.True(t, j.needed(t))
		require.NoError(t, j.recovery.Run(bg, RecoveryFailoverEvent, jc()))
		require.False(t, j.needed(t))

		e.patchCfg(t, "state", "RECOVERING") // a previous run was aborted
		require.True(t, j.needed(t))
	})

	e.run(t, "leadership ctx cancelled right after ForceState(target): status and the WR_RECOVERY audit still land", func(t *testing.T) {
		sid := e.insertSession(t, sessOver{State: "ACTIVE"})
		e.seedRedis(t, sid, core.StateActive, 3)
		e.flushAll(t)
		ctx, cancel := context.WithCancel(bg)
		defer cancel()
		j := e.jobs(func(d *RecoveryDeps) {
			d.Store = cancelAfterForce{RecoveryStore: d.Store, target: core.StateActive, cancel: cancel}
		})
		require.NoError(t, j.recovery.Run(ctx, RecoveryBootMissing, jc()))
		require.Error(t, ctx.Err())
		require.Equal(t, core.StateActive, e.cfg(t).State)
		require.Len(t, e.auditDetails(t, "WR_RECOVERY", sid), 1)
		n, err := e.rdb.Exists(bg, e.k.Status).Result()
		require.NoError(t, err)
		require.EqualValues(t, 1, n, "the status snapshot was written")
	})

	// ---------- W11: FLUSHALL → recovery ----------

	e.run(t, "W11 ACTIVE: nobody loses seq; new seqs > all old; no duplicate admission; revoked stays revoked; redeemWindow correct", func(t *testing.T) {
		sid := e.insertSession(t, sessOver{State: "ACTIVE"})
		e.seedRedis(t, sid, core.StateActive, 3)
		require.NoError(t, e.repo.RaiseCeiling(bg, sid, 50_030))
		e.setCeiling(t, 50_030)
		cids := uuids(30)
		for _, c := range cids {
			e.join(t, c, nil) // seqs 1..30
		}
		// N reached 5 at activeClock 1 s, then 20 at 650 s; now 700 s
		e.setServing(t, 20)
		e.setNum(t, e.k.ActiveClock, 700_000)
		e.addPassed(t, 1_000, 5)
		e.addPassed(t, 650_000, 20)
		for _, p := range [][2]int64{{1_000, 5}, {650_000, 20}, {700_000, 20}} {
			require.NoError(t, e.repo.AppendServingLog(bg, pg.ServingLogRow{SessionID: sid, ActiveClockMs: p[0], Serving: p[1], Issued: 30}))
		}
		admitted := cids[5] // seq 6
		jti, jwt := e.admit(t, sid, admitted, 6)
		revoked := cids[6] // seq 7
		_, err := e.repo.Revoke(bg, sid, []string{revoked}, "bot", staff, nil)
		require.NoError(t, err)
		require.NoError(t, e.rdb.Set(bg, e.k.RvCid(revoked), "1", time.Hour).Err())
		released := cids[7] // seq 8: gave the admission back (POST /wr/v1/release)
		relJti, _ := e.admit(t, sid, released, 8)
		ok, err := e.repo.ReleaseAdmission(bg, sid, released, relJti)
		require.NoError(t, err)
		require.True(t, ok)
		e.writeTickets(t, sid, cids)

		e.flushAll(t)
		j := e.jobs()
		require.True(t, j.needed(t))
		require.NoError(t, j.recovery.Run(bg, RecoveryBootMissing, jc()))

		cfg := e.cfg(t)
		require.Equal(t, core.StateActive, cfg.State)
		require.Equal(t, sid, cfg.SessionID)
		// cfg was lost: gen restarts from the clock (seconds), so it is new to every client
		require.Greater(t, cfg.Gen, time.Now().Unix()-60)
		require.Equal(t, core.SessionActive, e.liveSession(t).State) // RECOVERING never reached PG
		require.NotNil(t, e.get(t, e.k.Boot))
		require.False(t, j.needed(t))
		require.Equal(t, "20", *e.get(t, e.k.Serving))
		require.Equal(t, "700000", *e.get(t, e.k.ActiveClock))
		z, err := e.rdb.ZRangeWithScores(bg, e.k.Passed, 0, -1).Result()
		require.NoError(t, err)
		require.Equal(t, []redis.Z{{Score: 5, Member: "0000000000001000"}, {Score: 20, Member: "0000000000650000"},
			{Score: 20, Member: "0000000000700000"}}, z)
		require.Equal(t, "50030", *e.get(t, e.k.Issued))
		require.EqualValues(t, 100_030, e.num(t, e.k.Ceiling))
		require.EqualValues(t, 100_030, e.liveSession(t).IssuedCeiling)
		require.Equal(t, []store.Gap{{From: 31, To: 50_030}}, e.gaps(t))

		// nobody loses their number
		for i, c := range cids {
			if c == revoked {
				continue
			}
			require.EqualValues(t, i+1, *e.entry(t, c).Seq)
		}
		// reload / other device: same record
		r := e.join(t, cids[20], nil)
		require.Equal(t, store.JoinExisting, r.Kind)
		require.EqualValues(t, 21, seqOf(t, r))
		// newcomers above everything handed out before
		require.EqualValues(t, 50_031, seqOf(t, e.join(t, uuid.NewString(), nil)))
		// admission not issued twice
		rd, err := e.st.Redeem(bg, admitted, 6, uuid.NewString())
		require.NoError(t, err)
		require.Equal(t, store.RedeemAdmittedExisting, rd.Kind)
		require.Equal(t, jwt, rd.AdmJwt)
		_, err = e.rdb.ZScore(bg, e.k.Active, jti).Result()
		require.NoError(t, err)
		require.EqualValues(t, 2, e.entry(t, admitted).HoldsUsed)
		// revoked stays revoked
		require.NotNil(t, e.get(t, e.k.RvCid(revoked)), "rvc restored from waiting_room_revocation") // Go addition
		require.Equal(t, store.JoinRevoked, e.join(t, revoked, i64p(7)).Kind)
		rd, err = e.st.Redeem(bg, revoked, 7, uuid.NewString())
		require.NoError(t, err)
		require.Equal(t, store.RedeemError, rd.Kind)
		require.Equal(t, core.ErrRevoked, rd.Code)
		// a released admission: its token stays dead, the customer is not revoked
		require.NotNil(t, e.get(t, e.k.RvJti(relJti)), "rv:{jti} restored for the released admission")
		require.Nil(t, e.get(t, e.k.RvCid(released)), "a release is not a customer revocation")
		// passed restored → the window is measured from the real call time
		rd, err = e.st.Redeem(bg, cids[1], 2, uuid.NewString())
		require.NoError(t, err)
		require.Equal(t, core.ErrTicketExpired, rd.Code)
		rd, err = e.st.Redeem(bg, cids[14], 15, uuid.NewString())
		require.NoError(t, err)
		require.Equal(t, store.RedeemReserved, rd.Kind)

		raw, ok, err := e.st.ReadStatus(bg)
		require.NoError(t, err)
		require.True(t, ok)
		var status map[string]any
		require.NoError(t, json.Unmarshal([]byte(raw), &status))
		require.Equal(t, "ACTIVE", status["state"])
		require.EqualValues(t, 20, status["serving"])
		require.EqualValues(t, cfg.Gen, status["gen"])
		audit := e.auditDetails(t, "WR_RECOVERY", "")
		require.Len(t, audit, 1)
		require.Equal(t, "BOOT_MISSING", audit[0]["reason"])
		require.EqualValues(t, 30, audit[0]["restoredEntries"])
		require.EqualValues(t, 1, audit[0]["restoredAdmissions"])
	})

	e.run(t, "W11 PREQUEUE: pre-queue members stay in pre; revoked are kept out; opening then numbers them first", func(t *testing.T) {
		sid := e.insertSession(t, sessOver{State: "PREQUEUE"})
		e.seedRedis(t, sid, core.StatePrequeue, 3)
		require.NoError(t, e.repo.RaiseCeiling(bg, sid, 50_000))
		e.setCeiling(t, 50_000)
		pre := uuids(50)
		for _, c := range pre {
			e.join(t, c, nil)
		}
		e.writeTickets(t, sid, pre)
		revoked := pre[0]
		_, err := e.repo.Revoke(bg, sid, []string{revoked}, "bot", staff, nil)
		require.NoError(t, err)

		e.flushAll(t)
		j := e.jobs()
		require.True(t, j.needed(t))
		require.NoError(t, j.recovery.Run(bg, RecoveryBootMissing, jc()))
		require.Equal(t, core.StatePrequeue, e.cfg(t).State)
		members, err := e.rdb.SMembers(bg, e.k.Pre).Result()
		require.NoError(t, err)
		require.ElementsMatch(t, pre[1:], members)
		r := e.join(t, pre[3], nil)
		require.Equal(t, store.JoinExisting, r.Kind)
		require.Equal(t, core.EntryPre, r.Entry.Status)
		require.Nil(t, r.Entry.Seq)
		require.Equal(t, store.JoinRevoked, e.join(t, revoked, nil).Kind)

		require.NoError(t, j.opening.Run(bg, jc()))
		got := make([]int64, 0, 49)
		seen := map[int64]bool{}
		for _, c := range pre[1:] {
			s := *e.entry(t, c).Seq
			got = append(got, s)
			seen[s] = true
		}
		require.Len(t, seen, 49)
		lo, hi := minMax(got)
		require.Greater(t, seqOf(t, e.join(t, uuid.NewString(), nil)), hi)
		require.Greater(t, lo, int64(50_000)) // above every number the old Redis could have issued
	})

	e.run(t, "W11 OPENING: assigned keep their seq, the rest are numbered, no duplicates, newcomers above all", func(t *testing.T) {
		sid := e.insertSession(t, sessOver{State: "PREQUEUE"})
		e.seedRedis(t, sid, core.StatePrequeue, 3)
		e.setCeiling(t, 1_000_000)
		pre := uuids(6_000)
		e.joinAll(t, pre)
		e.writeTickets(t, sid, pre)
		// a joiner during OPENING (seq after the block), persisted by the writer
		during := uuid.NewString()
		crash := e.opening(hooks(OpeningHooks{
			AfterSeal: func(context.Context) error {
				e.join(t, during, nil)
				e.writeTickets(t, sid, []string{during})
				return nil
			},
			AfterLot: func(context.Context, int) error { return errors.New("crash") },
		}))
		require.ErrorContains(t, crash.Run(bg, jc()), "crash")
		before := map[string]*int64{}
		assigned := map[string]int64{}
		for _, c := range pre {
			s := e.ticket(t, sid, c).Seq
			before[c] = s
			if s != nil {
				assigned[c] = *s
			}
		}
		require.Len(t, assigned, 5_000)
		require.Equal(t, core.SessionOpening, e.liveSession(t).State)

		e.flushAll(t)
		require.NoError(t, e.jobs().recovery.Run(bg, RecoveryBootMissing, jc()))

		require.Equal(t, core.StateActive, e.cfg(t).State)
		require.Equal(t, core.SessionActive, e.liveSession(t).State)
		after := map[string]int64{}
		for _, c := range pre {
			s := e.entry(t, c).Seq
			require.NotNil(t, s)
			after[c] = *s
		}
		for c, s := range assigned {
			require.Equal(t, s, after[c])
		}
		duringSeq := *e.entry(t, during).Seq
		all := map[int64]bool{duringSeq: true}
		for _, s := range after {
			all[s] = true
		}
		require.Len(t, all, 6_001)
		for _, c := range pre {
			require.Equal(t, after[c], *e.ticket(t, sid, c).Seq)
		}
		// the remaining pre-queue customers got the free numbers of their batch: still ahead of OPENING joiners
		var remaining []int64
		for _, c := range pre {
			if before[c] == nil {
				remaining = append(remaining, after[c])
			}
		}
		require.Len(t, remaining, 1_000)
		require.Less(t, slices.Max(remaining), duringSeq)
		for _, s := range after {
			require.True(t, s >= 1 && s <= 6_000)
		}
		maxAll := duringSeq
		for s := range all {
			maxAll = max(maxAll, s)
		}
		require.Greater(t, seqOf(t, e.join(t, uuid.NewString(), nil)), maxAll)
	})

	e.run(t, "W11 OPENING, no OPENING joiner flushed: resumed seqs stay out of the gap and N walks through them", func(t *testing.T) {
		sid := e.insertSession(t, sessOver{State: "PREQUEUE", OpensAt: i64p(t0)})
		e.seedRedis(t, sid, core.StatePrequeue, 3)
		require.NoError(t, e.repo.RaiseCeiling(bg, sid, 1_000_000))
		e.setCeiling(t, 1_000_000)
		pre := uuids(6_000)
		e.joinAll(t, pre)
		e.writeTickets(t, sid, pre)
		crash := e.opening(hooks(OpeningHooks{AfterLot: func(context.Context, int) error { return errors.New("crash") }}))
		require.ErrorContains(t, crash.Run(bg, jc()), "crash")
		var remaining []string
		for _, c := range pre {
			if e.ticket(t, sid, c).Seq == nil {
				remaining = append(remaining, c)
			}
		}
		require.Len(t, remaining, 1_000)

		e.flushAll(t)
		require.NoError(t, e.jobs().recovery.Run(bg, RecoveryBootMissing, jc()))
		require.Equal(t, core.StateActive, e.cfg(t).State)
		seqs := make([]int64, 0, len(remaining))
		for _, c := range remaining {
			seqs = append(seqs, *e.entry(t, c).Seq)
		}
		lo, hi := minMax(seqs)
		require.EqualValues(t, 5_001, lo)
		require.EqualValues(t, 6_000, hi)
		for _, g := range e.gaps(t) {
			require.Greater(t, g.From, int64(6_000))
		}

		// N reaches the end of lot 0; the next ticks call 5001.. normally instead of jumping
		e.setServing(t, 5_000)
		hn := e.makeController(t, t0+10_000)
		r := hn.tick(t)
		require.EqualValues(t, 5_088, r.Serving)
		passed, err := e.rdb.ZRangeByScoreWithScores(bg, e.k.Passed, &redis.ZRangeBy{Min: "5001", Max: "6000"}).Result()
		require.NoError(t, err)
		require.NotEmpty(t, passed)
		require.EqualValues(t, 5_088, passed[0].Score) // first record past 5000 is one normal step, not the gap's end
	})

	e.run(t, "W11 interrupted recovery then a rerun keeps both gaps; one tick jumps N over both", func(t *testing.T) {
		sid := e.insertSession(t, sessOver{State: "ACTIVE", OpensAt: i64p(t0)})
		e.seedRedis(t, sid, core.StateActive, 3)
		require.NoError(t, e.repo.RaiseCeiling(bg, sid, 50_030))
		require.NoError(t, e.repo.AppendServingLog(bg, pg.ServingLogRow{SessionID: sid, ActiveClockMs: 5_000, Serving: 30, Issued: 30}))
		e.flushAll(t)

		ctx, cancel := context.WithCancel(bg)
		defer cancel()
		js := e.jobStore()
		js.setCeiling = func(orig func() (int64, error)) (int64, error) {
			r, err := orig()
			cancel() // the leader is lost right after the counters were restored
			return r, err
		}
		require.NoError(t, e.jobs(func(d *RecoveryDeps) { d.Store = js }).recovery.Run(ctx, RecoveryBootMissing, jc()))
		require.Equal(t, core.StateRecovering, e.cfg(t).State)
		require.Equal(t, []store.Gap{{From: 31, To: 50_030}}, e.gaps(t))

		j := e.jobs()
		require.True(t, j.needed(t))
		require.NoError(t, j.recovery.Run(bg, RecoveryBootMissing, jc()))
		require.Equal(t, []store.Gap{{From: 31, To: 50_030}, {From: 50_031, To: 100_030}}, e.gaps(t))
		require.Equal(t, "100030", *e.get(t, e.k.Issued))

		hn := e.makeController(t, t0+10_000)
		r := hn.tick(t)
		require.Equal(t, core.StateActive, r.State)
		require.EqualValues(t, 100_030, r.Serving)
		require.Empty(t, e.gaps(t))
	})

	// ---------- W12: failover without key loss ----------

	e.run(t, "W12: reconciles; a customer with a fresh admission is not admitted twice; newer Redis state wins", func(t *testing.T) {
		sid := e.insertSession(t, sessOver{State: "ACTIVE"})
		e.seedRedis(t, sid, core.StateActive, 5)
		require.NoError(t, e.repo.RaiseCeiling(bg, sid, 50_010))
		e.setCeiling(t, 50_010)
		cids := uuids(10)
		for _, c := range cids {
			e.join(t, c, nil)
		}
		e.setServing(t, 10)
		require.NoError(t, e.repo.AppendServingLog(bg, pg.ServingLogRow{SessionID: sid, ActiveClockMs: 1_000, Serving: 10, Issued: 10}))
		e.writeTickets(t, sid, cids)
		leaver := cids[9]
		_, err := e.st.Leave(bg, leaver) // in Redis only: the writer has not flushed yet
		require.NoError(t, err)

		cid := cids[2]
		jti, jwt := e.admit(t, sid, cid, 3)
		// the last few hundred ms of writes are lost on the promoted replica
		require.NoError(t, e.rdb.Del(bg, e.k.Entry(cid)).Err())
		require.NoError(t, e.rdb.ZRem(bg, e.k.Active, jti).Err())
		j := e.jobs()
		require.False(t, j.needed(t)) // boot is still there
		j.sink.OnEvent(adapters.RedisEvent{Type: "FAILOVER", At: time.Now().UnixMilli()})
		require.True(t, j.needed(t))
		genBefore := e.cfg(t).Gen
		require.NoError(t, j.recovery.Run(bg, RecoveryFailoverEvent, jc()))

		require.False(t, j.needed(t))
		cfg := e.cfg(t)
		require.Equal(t, core.StateActive, cfg.State)
		require.Equal(t, genBefore+2, cfg.Gen) // RECOVERING (+1), back to ACTIVE (+1)
		rd, err := e.st.Redeem(bg, cid, 3, uuid.NewString())
		require.NoError(t, err)
		require.Equal(t, store.RedeemAdmittedExisting, rd.Kind)
		require.Equal(t, jwt, rd.AdmJwt)
		_, err = e.rdb.ZScore(bg, e.k.Active, jti).Result()
		require.NoError(t, err)
		require.Equal(t, core.EntryAbandoned, e.entry(t, leaver).Status)
		require.Equal(t, "50010", *e.get(t, e.k.Issued))
		require.Equal(t, []store.Gap{{From: 11, To: 50_010}}, e.gaps(t))
	})

	// ---------- EntryRestorer (join branch 4) and Review#2 ----------

	e.run(t, "EntryRestorer: restores a matching ticket, refuses a mismatched seq, reports revoked", func(t *testing.T) {
		sid := e.insertSession(t, sessOver{State: "ACTIVE"})
		e.seedRedis(t, sid, core.StateActive, 3)
		e.setCeiling(t, 1_000)
		a, b := uuid.NewString(), uuid.NewString()
		e.join(t, a, nil)
		e.join(t, b, nil)
		e.writeTickets(t, sid, []string{a, b})
		require.NoError(t, e.rdb.Del(bg, e.k.Entry(a), e.k.Entry(b)).Err())
		_, err := e.repo.Revoke(bg, sid, []string{b}, "bot", staff, nil)
		require.NoError(t, err)
		r := NewEntryRestorer(e.st, e.repo, nil)

		require.Equal(t, store.JoinNeedPGRestore, e.join(t, a, i64p(1)).Kind)
		en, err := r.RestoreEntryFromPG(bg, sid, a, i64p(9))
		require.NoError(t, err)
		require.Nil(t, en)
		en, err = r.RestoreEntryFromPG(bg, sid, a, i64p(1))
		require.NoError(t, err)
		require.EqualValues(t, 1, *en.Seq)
		require.Equal(t, core.EntryWaiting, en.Status)
		j := e.join(t, a, i64p(1))
		require.Equal(t, store.JoinExisting, j.Kind)
		require.EqualValues(t, 1, seqOf(t, j))
		en, err = r.RestoreEntryFromPG(bg, sid, b, i64p(2))
		require.NoError(t, err)
		require.Equal(t, core.EntryRevoked, en.Status)
	})

	e.run(t, "Review#2: ticket from older epoch is treated as new user (new seq), not restored", func(t *testing.T) {
		old := e.insertSession(t, sessOver{State: "ACTIVE", Epoch: 7})
		e.seedRedis(t, old, core.StateActive, 3)
		e.setCeiling(t, 1_000)
		cid := uuid.NewString()
		for range 5 {
			e.join(t, uuid.NewString(), nil)
		}
		require.EqualValues(t, 6, seqOf(t, e.join(t, cid, nil)))
		e.writeTickets(t, old, []string{cid})
		_, err := e.pool.Exec(bg, `UPDATE waiting_room_session SET state='ENDED' WHERE id=$1`, old)
		require.NoError(t, err)
		sid := e.insertSession(t, sessOver{State: "ACTIVE", Epoch: 8})

		// a new session wipes the previous session's keys (they carry no epoch)
		c := defaultCfg()
		c.SessionID, c.Epoch = sid, 8
		ok, err := e.st.ResetForSession(bg, L, c)
		require.NoError(t, err)
		require.True(t, ok)
		require.Nil(t, e.entry(t, cid))
		require.Equal(t, L, *e.get(t, e.k.Leader))
		require.NotNil(t, e.get(t, e.k.Boot))
		e.setCeiling(t, 1_000)

		require.Equal(t, store.JoinNeedPGRestore, e.join(t, cid, i64p(6)).Kind)
		en, err := NewEntryRestorer(e.st, e.repo, nil).RestoreEntryFromPG(bg, sid, cid, i64p(6))
		require.NoError(t, err)
		require.Nil(t, en)
		r := e.join(t, cid, nil)
		require.Equal(t, store.JoinNew, r.Kind)
		require.EqualValues(t, 1, seqOf(t, r))
		require.Equal(t, core.EntryWaiting, r.Entry.Status)
	})

	e.run(t, "resetForSession removes cfg before scanning, so joins fail closed meanwhile", func(t *testing.T) {
		e.seedRedis(t, uuid.NewString(), core.StateActive, 3)
		// vi.spyOn(store, 'unlinkKeys'): record the commands a second client sends
		rec := &cmdRecorder{}
		rdb := redis.NewClient(e.rdb.Options())
		defer rdb.Close()
		rdb.AddHook(rec)
		s := store.New(rdb, "main")
		c := defaultCfg()
		c.SessionID = "new"
		ok, err := s.ResetForSession(bg, L, c)
		require.NoError(t, err)
		require.True(t, ok)
		first, scan := rec.firstScript(), rec.first("scan")
		require.GreaterOrEqual(t, first, 0)
		require.Less(t, first, scan)
		// unlink_keys.lua: KEYS = leader, ARGV = leaderId, keys…: the first script call unlinks only cfg
		args := rec.args(first)
		require.Equal(t, []any{L, e.k.Cfg}, args[len(args)-2:])
		require.Equal(t, "new", e.cfg(t).SessionID)
	})

	e.run(t, "resetForSession is leader-gated", func(t *testing.T) {
		e.acquire(t, "other")
		e.setIssued(t, 5)
		ok, err := e.st.ResetForSession(bg, L, defaultCfg())
		require.NoError(t, err)
		require.False(t, ok)
		require.Equal(t, "5", *e.get(t, e.k.Issued))
	})
}

// addPassed records that N reached serving at activeClockMs (same member format as advance.lua).
func (e *env) addPassed(t *testing.T, activeClockMs, serving int64) {
	t.Helper()
	require.NoError(t, e.rdb.ZAdd(bg, e.k.Passed, redis.Z{Score: float64(serving), Member: pad16(activeClockMs)}).Err())
}

func pad16(n int64) string { return fmt.Sprintf("%016d", n) }

// cmdRecorder is a go-redis hook that records every command's args in order.
type cmdRecorder struct {
	mu   sync.Mutex
	cmds [][]any
}

func (r *cmdRecorder) DialHook(next redis.DialHook) redis.DialHook { return next }
func (r *cmdRecorder) ProcessHook(next redis.ProcessHook) redis.ProcessHook {
	return func(ctx context.Context, cmd redis.Cmder) error {
		r.mu.Lock()
		r.cmds = append(r.cmds, append([]any(nil), cmd.Args()...))
		r.mu.Unlock()
		return next(ctx, cmd)
	}
}
func (r *cmdRecorder) ProcessPipelineHook(next redis.ProcessPipelineHook) redis.ProcessPipelineHook {
	return func(ctx context.Context, cmds []redis.Cmder) error {
		r.mu.Lock()
		for _, c := range cmds {
			r.cmds = append(r.cmds, append([]any(nil), c.Args()...))
		}
		r.mu.Unlock()
		return next(ctx, cmds)
	}
}

func (r *cmdRecorder) first(name string) int {
	r.mu.Lock()
	defer r.mu.Unlock()
	for i, c := range r.cmds {
		if n, _ := c[0].(string); strings.EqualFold(n, name) {
			return i
		}
	}
	return -1
}

func (r *cmdRecorder) firstScript() int {
	r.mu.Lock()
	defer r.mu.Unlock()
	for i, c := range r.cmds {
		if n, _ := c[0].(string); strings.EqualFold(n, "evalsha") || strings.EqualFold(n, "eval") {
			return i
		}
	}
	return -1
}

func (r *cmdRecorder) args(i int) []any {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.cmds[i]
}

// cancelAfterForce cancels the job's context right after the ForceState(target) point of no return.
type cancelAfterForce struct {
	RecoveryStore
	target core.WrState
	cancel func()
}

func (s cancelAfterForce) ForceState(ctx context.Context, id string, st core.WrState) (int64, bool, error) {
	g, ok, err := s.RecoveryStore.ForceState(ctx, id, st)
	if st == s.target {
		s.cancel()
	}
	return g, ok, err
}
