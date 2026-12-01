//go:build int

package controller

// Port of apps/queue/test/controller/admin-sync.int.test.ts (TS Task 10): admin writes go to PG only; the
// controller's version sync applies them to Redis (state via the leader-gated CAS transition, hard_pause
// via patchCfg), and never clears an automatic hard-pause unless an admin resume newer than the pause
// says so.

import (
	"fmt"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/dticket/backend/internal/wr/core"
)

// pgSet is what an admin action does in PG (the state CAS lives in admin.Service; here only the row change
// matters).
func (e *env) pgSet(t *testing.T, id, set string, args ...any) {
	t.Helper()
	_, err := e.pool.Exec(bg, `UPDATE waiting_room_session SET `+set+`, updated_at = clock_timestamp() WHERE id = $1`,
		append([]any{id}, args...)...)
	require.NoError(t, err)
}

func TestAdminSync(t *testing.T) {
	e := startEnv(t)

	// ---------- PG-driven state changes ----------

	e.run(t, "ACTIVE ⇄ PAUSED and → DRAINING follow PG within one tick", func(t *testing.T) {
		sid := e.insertSession(t, sessOver{State: "ACTIVE"})
		e.setIssued(t, 100_000) // people queued: DRAINING does not end at once
		hn := e.makeController(t, t0+10_000)
		hn.tick(t)
		require.Equal(t, core.StateActive, e.cfg(t).State)

		e.pgSet(t, sid, `state = 'PAUSED'`)
		r := hn.ticks(t, 1)
		require.Equal(t, core.StatePaused, r.State)
		require.Equal(t, core.StatePaused, e.cfg(t).State)

		e.pgSet(t, sid, `state = 'ACTIVE'`)
		require.Equal(t, core.StateActive, hn.ticks(t, 1).State)

		e.pgSet(t, sid, `state = 'DRAINING'`)
		r = hn.ticks(t, 1)
		require.Equal(t, core.StateDraining, r.State)
		require.Equal(t, "DRAINING", e.pgSessionState(t, sid))
	})

	e.run(t, "end: PG ENDED → Redis OFF from any state", func(t *testing.T) {
		sid := e.insertSession(t, sessOver{State: "ACTIVE"})
		hn := e.makeController(t, t0+10_000)
		hn.tick(t)
		row, err := e.repo.SessionByID(bg, sid)
		require.NoError(t, err)
		require.NoError(t, e.st.Arm(bg, int64(row.Epoch), sid)) // the gate's armed marker (fix round 2)
		e.setIssued(t, 10) // people still queued: the controller would not end it on its own
		e.pgSet(t, sid, `state = 'ENDED'`)
		r := hn.ticks(t, 1)
		require.Equal(t, core.StateOff, r.State)
		require.Equal(t, core.StateOff, e.cfg(t).State)
		require.Zero(t, e.rdb.Exists(bg, e.k.Armed).Val(), "the controller deletes the ended session's armed marker")
	})

	e.run(t, "open-prequeue: PG PREQUEUE while Redis OFF → PREQUEUE before prequeueAt", func(t *testing.T) {
		sid := e.insertSession(t, sessOver{State: "SCHEDULED", OpensAt: i64p(t0 + 60*minute)})
		hn := e.makeController(t, t0)
		hn.tick(t)
		require.Equal(t, core.StateOff, e.cfg(t).State)
		e.pgSet(t, sid, `state = 'PREQUEUE'`)
		require.Equal(t, core.StatePrequeue, hn.ticks(t, 1).State)
	})

	e.run(t, "open: PG OPENING while Redis PREQUEUE triggers the opening job before opensAt", func(t *testing.T) {
		sid := e.insertSession(t, sessOver{State: "PREQUEUE", OpensAt: i64p(t0 + 60*minute)})
		hn := e.makeController(t, t0)
		hn.tick(t)
		require.Equal(t, 0, hn.opening.Calls())
		e.pgSet(t, sid, `state = 'OPENING'`)
		r := hn.ticks(t, 1)
		require.True(t, r.OpeningTriggered)
		require.Equal(t, 1, hn.opening.Calls())
		// the job owns the seal (it writes OPENING); the controller does not write it
		require.Equal(t, core.StatePrequeue, e.cfg(t).State)
		hn.opening.settle(nil)
	})

	e.run(t, "open from SCHEDULED in one go: Redis OFF + PG OPENING → PREQUEUE, then the job", func(t *testing.T) {
		sid := e.insertSession(t, sessOver{State: "SCHEDULED", OpensAt: i64p(t0 + 60*minute)})
		hn := e.makeController(t, t0)
		hn.tick(t)
		e.pgSet(t, sid, `state = 'OPENING'`)
		require.Equal(t, core.StatePrequeue, hn.ticks(t, 1).State)
		hn.ticks(t, 1)
		require.Equal(t, 1, hn.opening.Calls())
		hn.opening.settle(nil)
	})

	e.run(t, "disallowed directions are ignored (PG ACTIVE never undoes Redis DRAINING)", func(t *testing.T) {
		sid := e.insertSession(t, sessOver{State: "ACTIVE"})
		hn := e.makeController(t, t0+10_000)
		hn.tick(t)
		e.patchCfg(t, "state", "DRAINING")
		e.setIssued(t, 5)
		e.pgSet(t, sid, `rate = 71`)
		hn.ticks(t, 1)
		require.Equal(t, core.StateDraining, e.cfg(t).State)
		require.Equal(t, "DRAINING", e.pgSessionState(t, sid)) // and PG catches up instead
	})

	// ---------- hard pause ----------

	e.run(t, "admin hard-pause / resume toggle Redis hardPause through the sync", func(t *testing.T) {
		sid := e.insertSession(t, sessOver{State: "ACTIVE"})
		hn := e.makeController(t, t0+10_000)
		hn.tick(t)
		e.pgSet(t, sid, `state = 'PAUSED', hard_pause = true`)
		hn.ticks(t, 1)
		c := e.cfg(t)
		require.Equal(t, core.StatePaused, c.State)
		require.True(t, c.HardPause)
		e.pgSet(t, sid, `state = 'ACTIVE', hard_pause = false, hard_pause_cleared_at = $2`, time.UnixMilli(hn.clock.t()))
		hn.ticks(t, 1)
		c = e.cfg(t)
		require.Equal(t, core.StateActive, c.State)
		require.False(t, c.HardPause)
	})

	e.run(t, "T7 safety: an auto hard-pause survives a sync of hard_pause=false unless an admin resume is newer", func(t *testing.T) {
		sid := e.insertSession(t, sessOver{State: "ACTIVE"})
		e.setIssued(t, 100_000)
		hn := e.makeController(t, t0+10_000)
		hn.tick(t)
		// a previous leader auto-paused and died before persisting it to PG
		pausedAt := hn.clock.t()
		e.patchCfg(t, "hardPause", "1", "autoHardPausedAt", fmt.Sprint(pausedAt))

		// unrelated admin edit: PG hard_pause=false, no resume → stays paused
		e.pgSet(t, sid, `message_vi = 'x'`)
		hn.ticks(t, 1)
		c := e.cfg(t)
		require.True(t, c.HardPause)
		require.NotNil(t, c.MessageVi)
		require.Equal(t, "x", *c.MessageVi)
		require.NotNil(t, c.AutoHardPausedAt)
		require.Equal(t, pausedAt, *c.AutoHardPausedAt)

		// a resume older than the pause does not count either
		e.pgSet(t, sid, `hard_pause_cleared_at = $2`, time.UnixMilli(pausedAt-1000))
		hn.ticks(t, 1)
		require.True(t, e.cfg(t).HardPause)

		// an admin resume after the pause clears it
		e.pgSet(t, sid, `hard_pause_cleared_at = $2`, time.UnixMilli(pausedAt+5000))
		hn.ticks(t, 1)
		c = e.cfg(t)
		require.False(t, c.HardPause)
		require.Nil(t, c.AutoHardPausedAt)
	})

	e.run(t, "the PG-outage auto-pause records autoHardPausedAt and a late flush does not undo a newer resume", func(t *testing.T) {
		sid := e.insertSession(t, sessOver{State: "ACTIVE"})
		e.setIssued(t, 100_000)
		hn := e.makeController(t, t0+10_000)
		hn.tick(t)
		e.srp.fail(-1, "LiveSession", "AppendServingLog", "RaiseCeiling", "UpdateSessionState", "SyncHoldsUsed",
			"ActiveAdmissionHolds", "Audit", "PersistAutoHardPause", "LatestServing")
		start := time.Now().UnixMilli()
		hn.ticks(t, 31)
		c := e.cfg(t)
		require.True(t, c.HardPause)
		// M2: Redis TIME (shared with admin.Service's resume stamp), not the controller's clock
		require.NotNil(t, c.AutoHardPausedAt)
		require.GreaterOrEqual(t, *c.AutoHardPausedAt, start-2000)
		require.LessOrEqual(t, *c.AutoHardPausedAt, time.Now().UnixMilli()+2000)
		require.Equal(t, c.AutoHardPausedAt, hn.c.AutoHardPausedAt())
		pausedAt := *c.AutoHardPausedAt
		// while PG was "down" for the controller, an admin resumed (newer than the pause)
		e.pgSet(t, sid, `hard_pause = false, hard_pause_cleared_at = $2`, time.UnixMilli(pausedAt+1000))
		e.srp.reset()
		hn.ticks(t, 1)
		require.False(t, e.pgHardPause(t, sid)) // the flush did not re-pause PG
		require.False(t, e.cfg(t).HardPause)
		require.Equal(t, 1, e.auditCount(t, "WR_AUTO_HARD_PAUSE"))
	})

	// ---------- writer-lag auto-pause (§9.2, T7/T9 handoff) ----------

	e.run(t, "max writerLag > 30 s → auto hard-pause, audited with reason WRITER_LAG", func(t *testing.T) {
		sid := e.insertSession(t, sessOver{State: "ACTIVE"})
		e.setIssued(t, 100_000)
		hn := e.makeController(t, t0+10_000)
		hn.tick(t)
		now := time.Now().UnixMilli()
		require.NoError(t, e.rdb.HSet(bg, e.k.WriterLag, "h1", fmt.Sprintf("1000:%d", now), "h2", fmt.Sprintf("30000:%d", now)).Err())
		hn.ticks(t, 5)
		require.False(t, e.cfg(t).HardPause) // 30 000 is not over the limit

		require.NoError(t, e.rdb.HSet(bg, e.k.WriterLag, "h2", fmt.Sprintf("30001:%d", time.Now().UnixMilli())).Err())
		hn.ticks(t, 5)
		c := e.cfg(t)
		require.True(t, c.HardPause)
		require.NotNil(t, c.AutoHardPausedAt)
		require.Less(t, abs64(*c.AutoHardPausedAt-time.Now().UnixMilli()), int64(5_000)) // Redis TIME (M2)
		require.Equal(t, c.AutoHardPausedAt, hn.c.AutoHardPausedAt())
		hn.ticks(t, 1)
		require.True(t, e.pgHardPause(t, sid))
		ds := e.auditDetails(t, "WR_AUTO_HARD_PAUSE", sid)
		require.Len(t, ds, 1)
		require.Equal(t, "WRITER_LAG", ds[0]["reason"])
		require.EqualValues(t, 30001, ds[0]["writerLagMs"])
	})

	e.run(t, "reads `lagMs:publishedAtMs` fields and ignores instances that stopped publishing (stale > 30 s)", func(t *testing.T) {
		e.insertSession(t, sessOver{State: "ACTIVE"})
		e.setIssued(t, 100_000)
		hn := e.makeController(t, t0+10_000)
		hn.tick(t)
		// a dead instance's last report would otherwise live on: the hash TTL is refreshed by the live ones
		now := time.Now().UnixMilli()
		require.NoError(t, e.rdb.HSet(bg, e.k.WriterLag, "dead", fmt.Sprintf("90000:%d", now-31_000), "live", fmt.Sprintf("100:%d", now)).Err())
		hn.ticks(t, 5)
		require.False(t, e.cfg(t).HardPause)
		require.NoError(t, e.rdb.HSet(bg, e.k.WriterLag, "live", fmt.Sprintf("45000:%d", time.Now().UnixMilli())).Err())
		hn.ticks(t, 5)
		require.True(t, e.cfg(t).HardPause)
	})
}
