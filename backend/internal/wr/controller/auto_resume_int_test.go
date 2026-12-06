//go:build int

package controller

// GO-API-136: the leader resumes an automatic hard pause by itself once its cause has been healthy for the whole
// window (Deps.AutoResumeHealthy, WR_AUTO_RESUME_HEALTHY_S), audited WR_AUTO_RESUME; a manual pause stays.

import (
	"fmt"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/dticket/backend/internal/wr/core"
)

const resumeWindow = 10 * time.Second

func withAutoResume(d *Deps) { d.AutoResumeHealthy = resumeWindow }

// every PG call of a tick fails (the §9.2 outage)
var pgCalls = []string{"LiveSession", "AppendServingLog", "RaiseCeiling", "UpdateSessionState", "SyncHoldsUsed",
	"ActiveAdmissionHolds", "Audit", "PersistAutoHardPause", "LatestServing", "CarriedOrders", "ProbeWrite", "AutoResume"}

func (e *env) pauseRow(t *testing.T, sid string) (hardPause, auto bool, reason *string) {
	t.Helper()
	require.NoError(t, e.pool.QueryRow(bg, `SELECT hard_pause, hard_pause_auto, hard_pause_reason FROM waiting_room_session WHERE id = $1`,
		sid).Scan(&hardPause, &auto, &reason))
	return
}

func TestAutoResume(t *testing.T) {
	e := startEnv(t)

	e.run(t, "PG outage → auto pause; PG healthy for the window → auto resume, audited; a failure restarts the window", func(t *testing.T) {
		sid := e.insertSession(t, sessOver{State: "ACTIVE"})
		e.setIssued(t, 100_000)
		hn := e.makeController(t, t0+10_000, withAutoResume)
		hn.tick(t)
		before := AutoResumeCount()

		e.srp.fail(-1, pgCalls...)
		hn.ticks(t, 31)
		require.True(t, e.cfg(t).HardPause)
		h, err := e.st.ReadQueueHealth(bg)
		require.NoError(t, err)
		require.NotNil(t, h)
		require.Equal(t, "down", h.Pg)
		require.Nil(t, h.HealthySinceMs, "no healthy window while PG is down")

		// PG back: the first tick persists the pause (+ its audit) and starts the window
		e.srp.reset()
		hn.ticks(t, 1)
		hp, auto, reason := e.pauseRow(t, sid)
		require.True(t, hp)
		require.True(t, auto)
		require.Equal(t, "PG_UNWRITABLE", *reason)
		require.True(t, e.cfg(t).HardPause)

		hn.ticks(t, 5)
		h, err = e.st.ReadQueueHealth(bg)
		require.NoError(t, err)
		require.Equal(t, "ok", h.Pg)
		require.NotNil(t, h.HealthySinceMs)
		require.NotNil(t, h.ResumesAtMs)
		require.Equal(t, *h.HealthySinceMs+resumeWindow.Milliseconds(), *h.ResumesAtMs)
		require.EqualValues(t, 10, h.AutoResumeAfterS)

		// one failed write: the window starts over
		e.srp.fail(1, "AppendServingLog")
		hn.ticks(t, 1)
		h, err = e.st.ReadQueueHealth(bg)
		require.NoError(t, err)
		require.Nil(t, h.HealthySinceMs)
		hn.ticks(t, 10) // 9 s healthy: not yet
		require.True(t, e.cfg(t).HardPause)
		require.Zero(t, e.auditCount(t, "WR_AUTO_RESUME"))

		r := hn.ticks(t, 1)
		require.False(t, r.HardPause)
		c := e.cfg(t)
		require.False(t, c.HardPause)
		require.Nil(t, c.AutoHardPausedAt)
		require.Equal(t, core.StateActive, c.State)
		require.Nil(t, hn.c.AutoHardPausedAt())
		hp, auto, reason = e.pauseRow(t, sid)
		require.False(t, hp)
		require.False(t, auto)
		require.Nil(t, reason)
		require.Equal(t, "ACTIVE", e.pgSessionState(t, sid))
		ds := e.auditDetails(t, "WR_AUTO_RESUME", sid)
		require.Len(t, ds, 1)
		require.Equal(t, "PG_UNWRITABLE", ds[0]["reason"])
		require.NotNil(t, ds[0]["pausedAt"])
		require.NotNil(t, ds[0]["healthySinceMs"])
		require.EqualValues(t, 0, ds[0]["writerLagMs"])
		require.Equal(t, before+1, AutoResumeCount())

		// the queue calls again, and nothing resumes twice
		r = hn.ticks(t, 1)
		require.Positive(t, r.Step)
		hn.ticks(t, 15)
		require.Equal(t, 1, e.auditCount(t, "WR_AUTO_RESUME"))
	})

	e.run(t, "writer lag: no resume while the lag holds, resume once it stays ≤ 30 s for the window", func(t *testing.T) {
		sid := e.insertSession(t, sessOver{State: "ACTIVE"})
		e.setIssued(t, 100_000)
		hn := e.makeController(t, t0+10_000, withAutoResume)
		hn.tick(t)
		require.NoError(t, e.rdb.HSet(bg, e.k.WriterLag, "h1", fmt.Sprintf("45000:%d", time.Now().UnixMilli())).Err())
		hn.ticks(t, 6)
		require.True(t, e.cfg(t).HardPause)
		hn.ticks(t, 20)
		require.True(t, e.cfg(t).HardPause, "the lag still holds")
		_, auto, reason := e.pauseRow(t, sid)
		require.True(t, auto)
		require.Equal(t, "WRITER_LAG", *reason)

		require.NoError(t, e.rdb.HSet(bg, e.k.WriterLag, "h1", fmt.Sprintf("100:%d", time.Now().UnixMilli())).Err())
		hn.ticks(t, int(resumeWindow/time.Second)+1)
		require.False(t, e.cfg(t).HardPause)
		ds := e.auditDetails(t, "WR_AUTO_RESUME", sid)
		require.Len(t, ds, 1)
		require.Equal(t, "WRITER_LAG", ds[0]["reason"])
		require.EqualValues(t, 100, ds[0]["writerLagMs"])
	})

	e.run(t, "a manual hard-pause is never cleared", func(t *testing.T) {
		sid := e.insertSession(t, sessOver{State: "ACTIVE"})
		e.setIssued(t, 100_000)
		hn := e.makeController(t, t0+10_000, withAutoResume)
		hn.tick(t)
		// what admin hard-pause writes (pg.ApplyAdminTransition)
		e.pgSet(t, sid, `state = 'PAUSED', hard_pause = true, hard_pause_auto = false, hard_pause_reason = 'MANUAL', hard_pause_at = now()`)
		hn.ticks(t, 30)
		c := e.cfg(t)
		require.True(t, c.HardPause)
		require.Equal(t, core.StatePaused, c.State)
		require.Zero(t, e.auditCount(t, "WR_AUTO_RESUME"))

	})

	e.run(t, "an admin hard-pause on top of an automatic one stays", func(t *testing.T) {
		sid := e.insertSession(t, sessOver{State: "ACTIVE"})
		e.setIssued(t, 100_000)
		hn := e.makeController(t, t0+10_000, withAutoResume)
		hn.tick(t)
		require.NoError(t, e.rdb.HSet(bg, e.k.WriterLag, "h1", fmt.Sprintf("45000:%d", time.Now().UnixMilli())).Err())
		hn.ticks(t, 6)
		require.True(t, e.cfg(t).HardPause)
		require.True(t, e.pgHardPause(t, sid))
		e.pgSet(t, sid, `state = 'PAUSED', hard_pause = true, hard_pause_auto = false, hard_pause_reason = 'MANUAL', hard_pause_at = now()`)
		require.NoError(t, e.rdb.HSet(bg, e.k.WriterLag, "h1", fmt.Sprintf("100:%d", time.Now().UnixMilli())).Err())
		hn.ticks(t, 30)
		require.True(t, e.cfg(t).HardPause)
		require.Zero(t, e.auditCount(t, "WR_AUTO_RESUME"))
	})

	e.run(t, "0 disables auto-resume", func(t *testing.T) {
		e.insertSession(t, sessOver{State: "ACTIVE"})
		e.setIssued(t, 100_000)
		hn := e.makeController(t, t0+10_000)
		hn.tick(t)
		require.NoError(t, e.rdb.HSet(bg, e.k.WriterLag, "h1", fmt.Sprintf("45000:%d", time.Now().UnixMilli())).Err())
		hn.ticks(t, 6)
		require.NoError(t, e.rdb.HSet(bg, e.k.WriterLag, "h1", fmt.Sprintf("100:%d", time.Now().UnixMilli())).Err())
		hn.ticks(t, 60)
		require.True(t, e.cfg(t).HardPause)
		require.Zero(t, e.auditCount(t, "WR_AUTO_RESUME"))
		h, err := e.st.ReadQueueHealth(bg)
		require.NoError(t, err)
		require.Zero(t, h.AutoResumeAfterS)
		require.Nil(t, h.ResumesAtMs)
	})
}
