//go:build int

package controller

// Go-only: Controller.Stop cancels the leadership ctx and waits for the jobs, so a job blocked in I/O must
// return promptly once its ctx is cancelled (not only between lots). Also: NewRole defaults the real jobs.

import (
	"context"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/dticket/backend/internal/wr/adapters"
	"github.com/dticket/backend/internal/wr/core"
)

// lockSessionRow holds a row lock on the session (SELECT … FOR UPDATE in an open tx), so any UPDATE of it
// (raiseCeiling, updateSessionState) blocks until the returned release is called.
func (e *env) lockSessionRow(t *testing.T, sid string) (release func()) {
	t.Helper()
	tx, err := e.pool.Begin(bg)
	require.NoError(t, err)
	_, err = tx.Exec(bg, `SELECT 1 FROM waiting_room_session WHERE id = $1 FOR UPDATE`, sid)
	require.NoError(t, err)
	done := false
	release = func() {
		if !done {
			done = true
			_ = tx.Rollback(bg)
		}
	}
	t.Cleanup(release)
	return release
}

// waitBlockedOnLock waits until some backend waits on a lock (the job's UPDATE behind lockSessionRow).
func (e *env) waitBlockedOnLock(t *testing.T) {
	t.Helper()
	until(t, 5*time.Second, func() bool {
		var n int
		err := e.pool.QueryRow(bg, `SELECT count(*)::int FROM pg_stat_activity WHERE wait_event_type = 'Lock'`).Scan(&n)
		return err == nil && n > 0
	})
}

// runCancelled starts run, waits until it blocks on the row lock, cancels, and returns how long run took
// to return after the cancel, plus its error.
func (e *env) runCancelled(t *testing.T, run func(ctx context.Context) error) (time.Duration, error) {
	t.Helper()
	ctx, cancel := context.WithCancel(bg)
	defer cancel()
	done := make(chan error, 1)
	go func() { done <- run(ctx) }()
	e.waitBlockedOnLock(t)
	select {
	case err := <-done:
		t.Fatalf("job returned before it was cancelled: %v", err)
	default:
	}
	at := time.Now()
	cancel()
	select {
	case err := <-done:
		return time.Since(at), err
	case <-time.After(5 * time.Second):
		t.Fatal("job did not return within 5 s of ctx cancel")
		return 0, nil
	}
}

func TestJobsHonourCancel(t *testing.T) {
	e := startEnv(t)

	e.run(t, "a running opening job blocked in PG returns within 1 s of ctx cancel and releases openLock", func(t *testing.T) {
		sid := e.prequeue(t, uuids(10), 0)
		// the ceiling must go up before the seal (S3): that PG write blocks behind the row lock
		_, err := e.pool.Exec(bg, `UPDATE waiting_room_session SET issued_ceiling = 0 WHERE id = $1`, sid)
		require.NoError(t, err)
		release := e.lockSessionRow(t, sid)
		took, err := e.runCancelled(t, func(ctx context.Context) error { return e.opening().Run(ctx, jc()) })
		release()
		require.NoError(t, err) // a cancelled run stops quietly, like an aborted TS run
		require.Less(t, took, time.Second)
		require.Nil(t, e.get(t, e.k.OpenLock))
		require.Equal(t, core.StatePrequeue, e.cfg(t).State)
		// the next leader's run finishes the opening
		require.NoError(t, e.opening().Run(bg, jc()))
		require.Equal(t, core.StateActive, e.cfg(t).State)
	})

	e.run(t, "a running recovery job blocked in PG returns within 1 s of ctx cancel; a rerun completes", func(t *testing.T) {
		sid := e.insertSession(t, sessOver{State: "ACTIVE"})
		e.seedRedis(t, sid, core.StateActive, 3)
		e.flushAll(t)
		release := e.lockSessionRow(t, sid) // step 2b raises the PG ceiling
		took, err := e.runCancelled(t, func(ctx context.Context) error {
			return e.jobs().recovery.Run(ctx, RecoveryBootMissing, jc())
		})
		release()
		require.NoError(t, err)
		require.Less(t, took, time.Second)
		require.Equal(t, core.StateRecovering, e.cfg(t).State)
		j := e.jobs()
		require.True(t, j.needed(t))
		require.NoError(t, j.recovery.Run(bg, RecoveryBootMissing, jc()))
		require.Equal(t, core.StateActive, e.cfg(t).State)
	})

	e.run(t, "Controller.Stop returns promptly while the real opening job is blocked in PG", func(t *testing.T) {
		sid := e.prequeue(t, uuids(10), 0)
		_, err := e.pool.Exec(bg, `UPDATE waiting_room_session SET issued_ceiling = 0 WHERE id = $1`, sid)
		require.NoError(t, err)
		c := New(Deps{Store: e.st, Repo: e.repo, Metrics: &adapters.DevMetrics{}, ID: L, Logger: discardLogger(),
			Opening: e.opening(), Recovery: e.jobs().recovery, Clock: func() time.Time { return time.UnixMilli(t0) }})
		// the job is started by the tick, outside it: lock only once the tick returned
		release := e.lockSessionRow(t, sid)
		require.True(t, c.triggerOpening())
		e.waitBlockedOnLock(t)
		ctx, cancel := context.WithTimeout(bg, 2*time.Second)
		defer cancel()
		at := time.Now()
		require.NoError(t, c.Stop(ctx))
		require.Less(t, time.Since(at), time.Second)
		require.False(t, c.openingInFlight.Load())
		release()
	})

	e.run(t, "NewRole defaults the opening and recovery jobs", func(t *testing.T) {
		c, err := NewRole(RoleOptions{Redis: e.rdb, Pool: e.pool, Metrics: &adapters.DevMetrics{}, Logger: discardLogger()})
		require.NoError(t, err)
		op, ok := c.opening.(*WrOpeningJob)
		require.True(t, ok, "%T", c.opening)
		rc, ok := c.recovery.(*WrRecoveryJob)
		require.True(t, ok, "%T", c.recovery)
		require.Same(t, op, rc.opening)
		require.NotNil(t, rc.sink)
	})
}
