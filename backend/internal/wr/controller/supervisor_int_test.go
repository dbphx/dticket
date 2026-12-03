//go:build int

package controller_test

// Supervisor: one controller role per live queue (main always), against real Redis + PG. An external test
// package so the admin service (which imports controller) can play the PATCH.

import (
	"context"
	"encoding/json"
	"errors"
	"log/slog"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/redis/go-redis/v9"
	"github.com/stretchr/testify/require"

	"github.com/dticket/backend/internal/platform"
	"github.com/dticket/backend/internal/testkit"
	"github.com/dticket/backend/internal/wr/adapters"
	"github.com/dticket/backend/internal/wr/admin"
	"github.com/dticket/backend/internal/wr/controller"
	"github.com/dticket/backend/internal/wr/core"
	"github.com/dticket/backend/internal/wr/pg"
	"github.com/dticket/backend/internal/wr/store"
)

func TestSupervisorStartsAndStopsQueues(t *testing.T) {
	ctx := context.Background()
	rdb, err := platform.NewRedis(testkit.StartRedis(t), platform.RedisTuning{})
	require.NoError(t, err)
	t.Cleanup(func() { _ = rdb.Close() })
	pool, err := platform.NewPGPool(ctx, testkit.StartPG(t), 10, 3*time.Second)
	require.NoError(t, err)
	t.Cleanup(pool.Close)
	require.NoError(t, rdb.Set(ctx, core.NewKeys(core.MainQid).Boot, "test-boot", 0).Err())
	repo := pg.NewRepo(pool)
	reg := store.NewRegistry(rdb)

	const poll, linger = 300 * time.Millisecond, time.Second
	sup := controller.NewSupervisor(controller.SupervisorOptions{
		Redis: rdb, Pool: pool, Metrics: &adapters.DevMetrics{}, Logger: slog.New(slog.DiscardHandler),
		Poll: poll, Linger: linger,
	})
	runCtx, cancel := context.WithCancel(ctx)
	defer cancel()
	done := make(chan error, 1)
	go func() { done <- sup.Run(runCtx) }()

	eventually := func(d time.Duration, what string, cond func() bool) time.Duration {
		t.Helper()
		start := time.Now()
		for time.Since(start) < d {
			if cond() {
				return time.Since(start)
			}
			time.Sleep(25 * time.Millisecond)
		}
		t.Fatalf("%s: not within %s", what, d)
		return 0
	}
	has := func(qs []string, q string) bool {
		for _, x := range qs {
			if x == q {
				return true
			}
		}
		return false
	}
	status := func(qid string) map[string]any {
		raw, err := rdb.Get(ctx, core.NewKeys(qid).Status).Result()
		if errors.Is(err, redis.Nil) {
			return nil
		}
		require.NoError(t, err)
		var m map[string]any
		require.NoError(t, json.Unmarshal([]byte(raw), &m))
		return m
	}
	held := func(qid string) bool {
		n, err := rdb.Exists(ctx, core.NewKeys(qid).Leader).Result()
		require.NoError(t, err)
		return n == 1
	}
	newEventSession := func(ev string) *pg.SessionRow {
		row, err := repo.CreateSession(ctx, pg.NewSession{PrequeueAt: time.Now().Add(30 * time.Minute), OpensAt: time.Now().Add(time.Hour),
			Rate: 5, CreatedBy: uuid.NewString(), QueueID: ev, EventID: &ev}, nil)
		require.NoError(t, err)
		return row
	}

	// main always runs, with or without a session
	eventually(2*poll, "main role", func() bool { return has(sup.Queues(), core.MainQid) && held(core.MainQid) })

	ev := uuid.NewString()
	sess := newEventSession(ev)
	eventually(2*poll+200*time.Millisecond, "E leader held", func() bool { return has(sup.Queues(), ev) && held(ev) })
	eventually(5*time.Second, "E status written", func() bool { s := status(ev); return s != nil && s["qid"] == ev })

	// an admin PATCH (PG only, bumps updated_at) reaches wr:E:cfg through E's own controller
	svc := admin.New(admin.Deps{Repo: repo, Store: reg.For(core.MainQid), Stores: reg})
	_, err = svc.PatchSession(ctx, sess.ID, map[string]any{"maxActive": float64(7)}, uuid.NewString())
	require.NoError(t, err)
	evStore := reg.For(ev)
	eventually(3*time.Second, "maxActive in wr:E:cfg", func() bool {
		c, err := evStore.ReadCfg(ctx)
		require.NoError(t, err)
		return c != nil && c.SessionID == sess.ID && c.MaxActive == 7
	})
	mc, err := reg.For(core.MainQid).ReadCfg(ctx)
	require.NoError(t, err)
	require.True(t, mc == nil || mc.SessionID != sess.ID, "main's cfg is untouched")

	// end it: OFF status first, the role lingers, then goes
	_, err = pool.Exec(ctx, `UPDATE waiting_room_session SET state = 'ENDED', updated_at = clock_timestamp() WHERE id = $1`, sess.ID)
	require.NoError(t, err)
	eventually(3*time.Second, "E status OFF", func() bool { s := status(ev); return s != nil && s["state"] == string(core.StateOff) })
	offAt := time.Now()
	require.True(t, has(sup.Queues(), ev), "lingers after its queue ended")
	eventually(linger+3*poll+time.Second, "E role gone", func() bool { return !has(sup.Queues(), ev) })
	require.GreaterOrEqual(t, time.Since(offAt), linger-2*poll)
	require.Equal(t, string(core.StateOff), status(ev)["state"])
	require.True(t, has(sup.Queues(), core.MainQid))

	// a later live session for the same queue starts a new role
	newEventSession(ev)
	eventually(2*poll+LeaderSlack, "E role back", func() bool { return has(sup.Queues(), ev) })
	eventually(controller.LeaderTTL+2*time.Second, "E leader held again", func() bool { return held(ev) })

	// graceful shutdown: Run cancels and waits for every role
	cancel()
	select {
	case err := <-done:
		require.NoError(t, err)
	case <-time.After(10 * time.Second):
		t.Fatal("supervisor did not stop")
	}
	require.Empty(t, sup.Queues())
}

// LeaderSlack: room for a poll that is in flight when the session appears.
const LeaderSlack = 200 * time.Millisecond
