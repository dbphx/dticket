//go:build int

package controller

// Port of apps/queue/test/controller/opening.int.test.ts (spec 06 §6.2: crash-safe opening job, W6, W7).

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"math"
	"regexp"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/stretchr/testify/require"

	"github.com/dticket/backend/internal/wr/core"
	"github.com/dticket/backend/internal/wr/pg"
	"github.com/dticket/backend/internal/wr/store"
)

func TestOpening(t *testing.T) {
	e := startEnv(t)

	// ---------- opening job (§6.2) ----------

	e.run(t, "W6: pre users all get smaller seqs than users who joined during OPENING; ≈uniform (chi-square)", func(t *testing.T) {
		pre := fixedUUIDs(10_000, "w6")
		e.prequeue(t, pre, 3)
		late := uuids(500)
		seed := sha256.Sum256([]byte("w6-seed")) // fixed: the test is deterministic
		job := e.opening(hooks(OpeningHooks{
			// 500 people arrive while the job is shuffling
			AfterSeal: func(context.Context) error { e.joinAll(t, late); return nil },
		}), func(d *OpeningDeps) { d.Seed = func() []byte { return seed[:] } })
		require.NoError(t, job.Run(bg, jc()))

		preSeqs := e.seqMap(t, pre)
		lateSeqs := e.seqMap(t, late)
		ps := make([]int64, 0, len(pre))
		for _, c := range pre {
			require.NotZero(t, preSeqs[c])
			ps = append(ps, preSeqs[c])
		}
		require.Equal(t, 10_000, distinct(preSeqs))
		lo, hi := minMax(ps)
		require.EqualValues(t, 4, lo)
		require.EqualValues(t, 10_003, hi)
		ls := make([]int64, 0, len(late))
		for _, c := range late {
			ls = append(ls, lateSeqs[c])
		}
		llo, _ := minMax(ls)
		require.Greater(t, llo, hi)

		// join order decile × seq decile: 10×10 table, 100 expected per cell, df = 81, χ²(0.99) ≈ 113.5
		var table [10][10]float64
		for i, c := range pre {
			s := preSeqs[c] - 4
			table[i/1000][s/1000]++
		}
		chi := 0.0
		for _, row := range table {
			for _, o := range row {
				chi += math.Pow(o-100, 2) / 100
			}
		}
		require.Less(t, chi, 113.5)
	})

	e.run(t, "OPENING persists all assignments to PG before state becomes ACTIVE and gen increments", func(t *testing.T) {
		pre := uuids(12_000) // > 2 lots of 5000
		sid := e.prequeue(t, pre, 0)
		var seenAtBeforeActive map[string]int64
		job := e.opening(hooks(OpeningHooks{BeforeActive: func(context.Context) error {
			seenAtBeforeActive = e.pgSeqMap(t, sid)
			require.Equal(t, core.StateOpening, e.cfg(t).State)
			return nil
		}}))
		genBefore := e.cfg(t).Gen
		require.NoError(t, job.Run(bg, jc()))

		require.Len(t, seenAtBeforeActive, 12_000)
		redis := e.seqMap(t, pre)
		for _, c := range pre {
			require.Equal(t, redis[c], seenAtBeforeActive[c])
		}
		cfg := e.cfg(t)
		require.Equal(t, core.StateActive, cfg.State)
		require.Equal(t, genBefore+1, cfg.Gen)
		require.Equal(t, core.SessionActive, e.liveSession(t).State)
		batch, err := e.repo.OpenBatch(bg, sid)
		require.NoError(t, err)
		require.Equal(t, 1, batch.BatchNo)
		require.EqualValues(t, 1, batch.BaseSeq)
		require.Equal(t, 12_000, batch.Size)
		require.Equal(t, "ASSIGNED", batch.Status)
		n, err := e.rdb.Exists(bg, e.k.PreSnap, e.k.OpenSeal).Result()
		require.NoError(t, err)
		require.Zero(t, n)
		// ceiling ≥ issued + 50 000, PG first
		s := e.liveSession(t)
		require.GreaterOrEqual(t, s.IssuedCeiling, int64(62_000))
		require.Equal(t, s.IssuedCeiling, e.num(t, e.k.Ceiling))
		var statuses []string
		rows, err := e.pool.Query(bg, `SELECT status FROM waiting_room_ticket WHERE session_id=$1 GROUP BY status`, sid)
		require.NoError(t, err)
		for rows.Next() {
			var st string
			require.NoError(t, rows.Scan(&st))
			statuses = append(statuses, st)
		}
		rows.Close()
		require.Equal(t, []string{"WAITING"}, statuses)
		audit := e.auditDetails(t, "WR_OPENING", "")
		require.Len(t, audit, 1)
		require.Equal(t, hex.EncodeToString(batch.Seed), audit[0]["seed"])
		require.EqualValues(t, 12_000, audit[0]["size"])
		require.EqualValues(t, 12_000, audit[0]["assigned"])
		require.EqualValues(t, 0, audit[0]["dropped"])
		require.IsType(t, float64(0), audit[0]["durationMs"])
	})

	e.run(t, "drops users who left after the seal; their number stays a gap", func(t *testing.T) {
		pre := uuids(20)
		sid := e.prequeue(t, pre, 0)
		gone := pre[:3]
		job := e.opening(hooks(OpeningHooks{AfterSeal: func(context.Context) error {
			for _, c := range gone {
				if _, err := e.st.Leave(bg, c); err != nil {
					return err
				}
			}
			return nil
		}}))
		require.NoError(t, job.Run(bg, jc()))
		m := e.seqMap(t, pre)
		for _, c := range gone {
			require.Zero(t, m[c])
			require.Equal(t, core.EntryAbandoned, e.entry(t, c).Status)
		}
		kept := map[string]int64{}
		for _, c := range pre[3:] {
			kept[c] = m[c]
			require.True(t, m[c] >= 1 && m[c] <= 20)
		}
		require.Equal(t, 17, distinct(kept))
		require.Len(t, e.pgSeqMap(t, sid), 17)
		a := e.auditDetails(t, "WR_OPENING", "")[0]
		require.EqualValues(t, 20, a["size"])
		require.EqualValues(t, 17, a["assigned"])
		require.EqualValues(t, 3, a["dropped"])
	})

	e.run(t, "W7: crash after seal / mid-batch / before ACTIVE → rerun gives identical cid→seq, no gaps or dupes", func(t *testing.T) {
		pre := uuids(11_000)
		seed := make([]byte, 32)
		_, _ = rand.Read(seed)
		e.reset(t)
		e.prequeue(t, pre, 10)
		require.NoError(t, e.opening(func(d *OpeningDeps) { d.Seed = func() []byte { return seed } }).Run(bg, jc()))
		want := e.seqMap(t, pre)
		require.Equal(t, 11_000, distinct(want))

		boom := errors.New("crash")
		points := []struct {
			name  string
			hooks OpeningHooks
		}{
			{"after seal", OpeningHooks{AfterSeal: func(context.Context) error { return boom }}},
			{"mid-batch", OpeningHooks{AfterLot: func(_ context.Context, i int) error {
				if i == 0 {
					return boom
				}
				return nil
			}}},
			{"before ACTIVE", OpeningHooks{BeforeActive: func(context.Context) error { return boom }}},
		}
		for _, p := range points {
			e.reset(t)
			sid := e.prequeue(t, pre, 10)
			// a crash: a different random seed would be drawn on the rerun, the stored batch row must win
			n := 0
			seedFn := func() []byte {
				n++
				if n == 1 {
					return seed
				}
				b := make([]byte, 32)
				_, _ = rand.Read(b)
				return b
			}
			err := e.opening(hooks(p.hooks), func(d *OpeningDeps) { d.Seed = seedFn }).Run(bg, jc())
			require.ErrorIs(t, err, boom, p.name)
			require.Equal(t, core.StateOpening, e.cfg(t).State, p.name)
			require.NoError(t, e.opening(func(d *OpeningDeps) { d.Seed = seedFn }).Run(bg, jc()), p.name)

			require.Equal(t, want, e.seqMap(t, pre), p.name)
			require.Equal(t, want, e.pgSeqMap(t, sid), p.name)
			require.Equal(t, core.StateActive, e.cfg(t).State, p.name)
			// newcomers after the rerun still get numbers above the block
			fresh := e.join(t, uuid.NewString(), nil)
			require.Equal(t, store.JoinNew, fresh.Kind, p.name)
			require.EqualValues(t, 11_011, seqOf(t, fresh), p.name)
		}
	})

	e.run(t, "does nothing when openLock is held by someone else; leader-gated", func(t *testing.T) {
		e.prequeue(t, uuids(5), 0)
		require.NoError(t, e.rdb.Set(bg, e.k.OpenLock, "other", 10*time.Second).Err())
		require.NoError(t, e.opening().Run(bg, jc()))
		require.Equal(t, core.StatePrequeue, e.cfg(t).State)

		require.NoError(t, e.rdb.Del(bg, e.k.OpenLock).Err())
		require.NoError(t, e.rdb.Set(bg, e.k.Leader, "ctl-B", 10*time.Second).Err())
		require.NoError(t, e.opening().Run(bg, jc()))
		require.Equal(t, core.StatePrequeue, e.cfg(t).State)
	})

	e.run(t, "openLock is per run: a concurrent run of the same leader neither runs nor releases the lock", func(t *testing.T) {
		e.prequeue(t, uuids(5), 0)
		var lockDuring *string
		job := e.opening(hooks(OpeningHooks{AfterSeal: func(context.Context) error {
			if err := e.opening().Run(bg, jc()); err != nil { // same leaderId
				return err
			}
			lockDuring = e.get(t, e.k.OpenLock)
			return nil
		}}))
		require.NoError(t, job.Run(bg, jc()))
		require.NotNil(t, lockDuring)
		require.Regexp(t, regexp.MustCompile("^"+L+":"), *lockDuring)
		require.Equal(t, core.StateActive, e.cfg(t).State)
		require.Nil(t, e.get(t, e.k.OpenLock))
		require.Equal(t, 1, e.auditCount(t, "WR_OPENING"))
	})

	e.run(t, "crash between the PG and Redis halves of a lot, then the customer leaves: PG ends ABANDONED", func(t *testing.T) {
		pre := uuids(10)
		sid := e.prequeue(t, pre, 0)
		js := e.jobStore()
		js.assignOpen = func(func() (int64, []string, error)) (int64, []string, error) { return 0, nil, errors.New("crash") }
		err := e.opening(func(d *OpeningDeps) { d.Store = js }).Run(bg, jc())
		require.ErrorContains(t, err, "crash")
		gone := pre[0]
		require.Equal(t, core.EntryWaiting, e.ticket(t, sid, gone).Status) // PG got the seq, Redis did not
		_, err = e.st.Leave(bg, gone)
		require.NoError(t, err)
		en := e.entry(t, gone)
		// the 1 s writer flushes the leave
		require.NoError(t, e.repo.UpsertTicketsSync(bg, sid, []pg.TicketRow{{CustomerID: gone, Seq: en.Seq, Status: en.Status,
			JoinedAt: time.Now(), UpdatedAt: time.Now()}}))
		require.NoError(t, e.opening().Run(bg, jc()))
		tk := e.ticket(t, sid, gone)
		require.Equal(t, core.EntryAbandoned, tk.Status)
		require.Nil(t, tk.Seq)
		require.Equal(t, core.StateActive, e.cfg(t).State)
		require.Equal(t, 9, distinct(e.seqMap(t, pre[1:])))
	})

	e.run(t, "stops cleanly between lots when the signal aborts; a rerun finishes", func(t *testing.T) {
		pre := uuids(11_000)
		sid := e.prequeue(t, pre, 0)
		ctx, cancel := context.WithCancel(bg)
		defer cancel()
		job := e.opening(hooks(OpeningHooks{AfterLot: func(context.Context, int) error { cancel(); return nil }}))
		require.NoError(t, job.Run(ctx, jc()))
		require.Equal(t, core.StateOpening, e.cfg(t).State)
		require.Len(t, e.pgSeqMap(t, sid), 5_000)
		require.Nil(t, e.get(t, e.k.OpenLock))
		require.NoError(t, e.opening().Run(bg, jc()))
		require.Equal(t, core.StateActive, e.cfg(t).State)
		require.Equal(t, 11_000, distinct(e.seqMap(t, pre)))
	})

	// ---------- admin end during OPENING (Task 10 fix 1: CAS state writes) ----------

	e.run(t, "end landing as the job finishes: PG stays ENDED and Redis converges to OFF", func(t *testing.T) {
		sid := e.prequeue(t, uuids(20), 0)
		js := e.jobStore()
		// the admin ends the session between the job's last PG check and its Redis finish
		js.finishOpen = func(orig func() (bool, error)) (bool, error) {
			e.endInPg(t, sid)
			return orig()
		}
		require.NoError(t, e.opening(func(d *OpeningDeps) { d.Store = js }).Run(bg, jc()))
		require.Equal(t, "ENDED", e.pgSessionState(t, sid))
		require.Equal(t, core.StateActive, e.cfg(t).State) // flipped before the PG CAS failed
		hn := e.makeController(t, t0)
		hn.tick(t)
		require.Equal(t, core.StateOff, e.cfg(t).State)
		require.Equal(t, "ENDED", e.pgSessionState(t, sid))
	})

	e.run(t, "end before the finish: Redis never goes ACTIVE", func(t *testing.T) {
		sid := e.prequeue(t, uuids(20), 0)
		job := e.opening(hooks(OpeningHooks{BeforeActive: func(context.Context) error { e.endInPg(t, sid); return nil }}))
		require.NoError(t, job.Run(bg, jc()))
		require.Equal(t, "ENDED", e.pgSessionState(t, sid))
		require.Equal(t, core.StateOpening, e.cfg(t).State)
		e.makeController(t, t0).tick(t)
		require.Equal(t, core.StateOff, e.cfg(t).State)
	})

	e.run(t, "timed transitions do not resurrect an ENDED session (SCHEDULED + prequeueAt)", func(t *testing.T) {
		sid := e.insertSession(t, sessOver{State: "SCHEDULED"})
		hn := e.makeController(t, t0-20*minute)
		hn.tick(t) // seeds OFF
		e.sst.onCounters(1, func(orig func() (store.Counters, error)) (store.Counters, error) {
			e.endInPg(t, sid)
			return orig()
		})
		hn.clock.set(t0 - 10*minute) // past prequeueAt
		hn.tick(t)
		require.Equal(t, "ENDED", e.pgSessionState(t, sid))
		hn.tick(t)
		require.Equal(t, core.StateOff, e.cfg(t).State)
	})

	// ---------- S3: ceiling raised before the seal ----------

	e.run(t, "S3: a join right after sealing a pre-queue bigger than the ceiling gap gets a number (no WR_RECOVERING)", func(t *testing.T) {
		sid := e.prequeue(t, uuids(60), 0)
		// the ceiling the controller kept in PREQUEUE (issued 0 + block), here smaller than the pre-queue
		_, err := e.pool.Exec(bg, `UPDATE waiting_room_session SET issued_ceiling = 40 WHERE id = $1`, sid)
		require.NoError(t, err)
		e.setCeiling(t, 40)
		var joined store.JoinOutcome
		job := e.opening(hooks(OpeningHooks{AfterSeal: func(context.Context) error {
			var err error
			joined, err = e.st.Join(bg, uuid.NewString(), nil)
			return err
		}}))
		require.NoError(t, job.Run(bg, jc()))
		require.Equal(t, store.JoinNew, joined.Kind)
		require.EqualValues(t, 61, seqOf(t, joined))
		pgc := e.pgCeiling(t, sid)
		require.GreaterOrEqual(t, pgc, int64(60+50_000))
		require.LessOrEqual(t, e.num(t, e.k.Ceiling), pgc) // PG first
	})

	// ---------- M1: crash between Redis ACTIVE and PG ACTIVE ----------

	e.run(t, "M1: next leader tick sets PG ACTIVE (audited); admin hard-pause works; closesAt ends the session in PG for good", func(t *testing.T) {
		sid := e.prequeue(t, uuids(20), 0)
		boom := errors.New("crash after finish")
		err := e.opening(hooks(OpeningHooks{AfterFinish: func(context.Context) error { return boom }})).Run(bg, jc())
		require.ErrorIs(t, err, boom)
		require.Equal(t, core.StateActive, e.cfg(t).State)
		require.Equal(t, "OPENING", e.pgSessionState(t, sid))

		hn := e.makeController(t, t0)
		hn.tick(t)
		require.Equal(t, "ACTIVE", e.pgSessionState(t, sid))
		require.Len(t, e.auditDetails(t, "WR_OPENING_RECONCILED", sid), 1)

		// the real admin.Service.Action (PG CAS on the allowed from-states, audited)
		e.adminAction(t, sid, "hard-pause")
		require.Equal(t, "PAUSED", e.pgSessionState(t, sid))
		e.adminAction(t, sid, "resume")
		require.Equal(t, "ACTIVE", e.pgSessionState(t, sid))
		require.Len(t, e.auditDetails(t, "WR_HARD_PAUSE", sid), 1)
		require.Len(t, e.auditDetails(t, "WR_RESUME", sid), 1)

		closesAt := hn.clock.t() + 60_000
		_, err = e.pool.Exec(bg, `UPDATE waiting_room_session SET closes_at = $2, updated_at = clock_timestamp() WHERE id = $1`,
			sid, time.UnixMilli(closesAt))
		require.NoError(t, err)
		hn.tick(t) // syncs cfg (closesAt) and applies the resume
		require.Equal(t, core.StateActive, e.cfg(t).State)
		hn.clock.set(closesAt + 1_000)
		for i := 0; i < 5 && e.cfg(t).State != core.StateOff; i++ {
			hn.ticks(t, 1)
		}
		require.Equal(t, core.StateOff, e.cfg(t).State)
		require.Equal(t, "ENDED", e.pgSessionState(t, sid))
		hn.ticks(t, 3) // never reopened
		require.Equal(t, core.StateOff, e.cfg(t).State)
		require.Equal(t, "ENDED", e.pgSessionState(t, sid))
		require.Equal(t, 0, hn.opening.Calls())
	})

	e.run(t, "M1: the controller catching PG up while the job is between its halves: the job still writes WR_OPENING", func(t *testing.T) {
		sid := e.prequeue(t, uuids(10), 0)
		job := e.opening(hooks(OpeningHooks{AfterFinish: func(ctx context.Context) error {
			_, err := e.repo.UpdateSessionState(ctx, sid, core.SessionActive, []core.SessionState{core.SessionOpening})
			return err
		}}))
		require.NoError(t, job.Run(bg, jc()))
		require.Equal(t, "ACTIVE", e.pgSessionState(t, sid))
		require.Len(t, e.auditDetails(t, "WR_OPENING", sid), 1)
	})

	e.run(t, "leadership ctx cancelled right after FinishOpening: PG ACTIVE and the WR_OPENING audit still land", func(t *testing.T) {
		sid := e.prequeue(t, uuids(10), 0)
		ctx, cancel := context.WithCancel(bg)
		defer cancel()
		job := e.opening(hooks(OpeningHooks{AfterFinish: func(context.Context) error { cancel(); return nil }}))
		require.NoError(t, job.Run(ctx, jc()))
		require.Error(t, ctx.Err())
		require.Equal(t, core.StateActive, e.cfg(t).State)
		require.Equal(t, "ACTIVE", e.pgSessionState(t, sid))
		require.Len(t, e.auditDetails(t, "WR_OPENING", sid), 1)
	})

	e.run(t, "M1: Redis OPENING + PG SCHEDULED (PG PREQUEUE write lost) → PG PREQUEUE, so the job can finish", func(t *testing.T) {
		sid := e.prequeue(t, uuids(10), 0)
		_, err := e.st.SealPrequeue(bg, L)
		require.NoError(t, err)
		_, err = e.pool.Exec(bg, `UPDATE waiting_room_session SET state = 'SCHEDULED' WHERE id = $1`, sid)
		require.NoError(t, err)
		e.makeController(t, t0).tick(t)
		require.Equal(t, "PREQUEUE", e.pgSessionState(t, sid))
		require.NoError(t, e.opening().Run(bg, jc()))
		require.Equal(t, core.StateActive, e.cfg(t).State)
		require.Equal(t, "ACTIVE", e.pgSessionState(t, sid))
	})

	e.run(t, "M1: Redis OFF + PG OPENING after the opening ran (left by the old bug) → PG ENDED, never reopened", func(t *testing.T) {
		sid := e.prequeue(t, uuids(10), 0)
		require.NoError(t, e.opening().Run(bg, jc()))
		_, err := e.pool.Exec(bg, `UPDATE waiting_room_session SET state = 'OPENING' WHERE id = $1`, sid)
		require.NoError(t, err)
		e.patchCfg(t, "state", "OFF")
		hn := e.makeController(t, t0)
		hn.ticks(t, 2)
		require.Equal(t, "ENDED", e.pgSessionState(t, sid))
		require.Equal(t, core.StateOff, e.cfg(t).State)
		require.Equal(t, 0, hn.opening.Calls())
	})
}

// adminAction runs the real admin.Service.Action (hard-pause | resume) as staff on this env's PG and
// Redis. admin imports controller, so this package's internal tests cannot import it: AdminActionForTest
// is set by admin_action_ext_int_test.go (package controller_test).
func (e *env) adminAction(t *testing.T, sid, action string) {
	t.Helper()
	require.NotNil(t, AdminActionForTest, "admin_action_ext_int_test.go did not register AdminActionForTest")
	state, err := AdminActionForTest(bg, e.repo, e.st, sid, action)
	require.NoError(t, err, "admin %s", action)
	require.NotEmpty(t, state)
}
