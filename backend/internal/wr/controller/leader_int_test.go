//go:build int

package controller

// Port of apps/queue/test/controller/leader.int.test.ts.

import (
	"context"
	"fmt"
	"log/slog"
	"os"
	"regexp"
	"strconv"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/dticket/backend/internal/wr/adapters"
	"github.com/dticket/backend/internal/wr/store"
)

func TestLeader(t *testing.T) {
	e := startEnv(t)
	leader := func(t *testing.T) string {
		if v := e.get(t, e.k.Leader); v != nil {
			return *v
		}
		return ""
	}
	serving := func(t *testing.T) int64 {
		v := e.get(t, e.k.Serving)
		if v == nil {
			return 0
		}
		n, err := strconv.ParseInt(*v, 10, 64)
		require.NoError(t, err)
		return n
	}
	stop := func(t *testing.T, c *Controller) {
		ctx, cancel := context.WithTimeout(bg, 5*time.Second)
		defer cancel()
		require.NoError(t, c.Stop(ctx))
	}

	// ---------- leader (§6.1 step 1, §9.2) ----------

	e.run(t, "W15: killing leader → second controller takes over within 3s; non-leader advance rejected", func(t *testing.T) {
		e.insertSession(t, sessOver{State: "ACTIVE", OpensAt: i64p(time.Now().UnixMilli() - 10_000)})
		e.setIssued(t, 1_000_000)
		opts := func(id string) func(*Deps) {
			return func(d *Deps) {
				d.Clock, d.LeaderTTL, d.Interval, d.ID = wallClock, 600*time.Millisecond, 100*time.Millisecond, id
			}
		}
		A := e.makeController(t, 0, opts("ctl-A"))
		B := e.makeController(t, 0, opts("ctl-B"))

		require.NoError(t, A.c.Start(bg))
		until(t, 3*time.Second, func() bool { return leader(t) == "ctl-A" && serving(t) > 0 })
		require.NoError(t, B.c.Start(bg))
		time.Sleep(400 * time.Millisecond)
		require.Equal(t, "ctl-A", leader(t))

		stop(t, A.c) // process dies: no graceful release
		before := serving(t)
		took := until(t, 3*time.Second, func() bool { return leader(t) == "ctl-B" })
		require.Less(t, took, 3*time.Second)
		until(t, 3*time.Second, func() bool { return serving(t) > before }) // B keeps calling numbers

		// A still believes it is leader: its next tick must notice and mutate nothing
		stop(t, B.c)
		frozen := serving(t)
		clock := e.get(t, e.k.ActiveClock)
		r := A.tick(t)
		require.False(t, r.Leader)
		require.Equal(t, frozen, serving(t))
		require.Equal(t, clock, e.get(t, e.k.ActiveClock))
		_, _, err := e.st.Advance(bg, "ctl-A", 10, 1_000, true, true)
		require.ErrorIs(t, err, store.ErrNotLeader)
		ok, err := e.st.WriteStatus(bg, "ctl-A", "{}")
		require.NoError(t, err)
		require.False(t, ok)
	})

	e.run(t, "a non-leader tick mutates nothing", func(t *testing.T) {
		e.insertSession(t, sessOver{State: "ACTIVE"})
		require.NoError(t, e.rdb.Set(bg, e.k.Leader, "someone-else", 10*time.Second).Err())
		hn := e.makeController(t, t0)
		r := hn.tick(t)
		require.False(t, r.Leader)
		require.Zero(t, r.Step)
		c, err := e.st.ReadCfg(bg)
		require.NoError(t, err)
		require.Nil(t, c)
		require.Nil(t, e.get(t, e.k.Status))
	})

	e.run(t, "renews with the configured TTL (PX 3000 by default)", func(t *testing.T) {
		e.insertSession(t, sessOver{State: "ACTIVE"})
		hn := e.makeController(t, t0)
		hn.tick(t)
		hn.tick(t)
		pttl, err := e.rdb.PTTL(bg, e.k.Leader).Result()
		require.NoError(t, err)
		require.Greater(t, pttl, 2_000*time.Millisecond)
		require.LessOrEqual(t, pttl, 3_000*time.Millisecond)
		require.Equal(t, "ctl-A", hn.c.ID())
	})

	e.run(t, "default id is hostname-pid-random", func(t *testing.T) {
		hn := e.makeController(t, t0, func(d *Deps) { d.ID = "" })
		require.Regexp(t, regexp.MustCompile(fmt.Sprintf(`-%d-[0-9a-f]+$`, os.Getpid())), hn.c.ID())
		host, err := os.Hostname()
		require.NoError(t, err)
		require.Regexp(t, "^"+regexp.QuoteMeta(host)+"-", hn.c.ID())
	})

	// ---------- job ctx (fix round 1, Important #2) ----------

	e.run(t, "jobs get the leader id and a signal aborted on lost leadership and on stop()", func(t *testing.T) {
		e.insertSession(t, sessOver{State: "PREQUEUE"})
		hn := e.makeController(t, t0) // clock = opensAt → opening triggered
		hn.tick(t)
		jctx, jc := hn.opening.last()
		require.Equal(t, "ctl-A", jc.LeaderID)
		require.NoError(t, jctx.Err())
		require.NoError(t, e.rdb.Set(bg, e.k.Leader, "ctl-B", 10*time.Second).Err())
		require.False(t, hn.tick(t).Leader)
		require.Error(t, jctx.Err())

		require.NoError(t, e.rdb.Del(bg, e.k.Leader).Err())
		hr := e.makeController(t, t0, func(d *Deps) { d.ID = "ctl-R" })
		hr.recovery.need.Store(true)
		hr.tick(t)
		until(t, 2*time.Second, func() bool { _, c, _ := hr.recovery.snapshot(); return c != nil })
		_, rctx, rjc := hr.recovery.snapshot()
		require.Equal(t, "ctl-R", rjc.LeaderID)
		require.NoError(t, rctx.Err())
		stop(t, hr.c)
		require.Error(t, rctx.Err())
	})

	e.run(t, "createController passes an explicit id", func(t *testing.T) {
		hn := e.makeController(t, t0)
		c, err := NewRole(RoleOptions{
			Redis: e.rdb, Pool: e.pool, Metrics: hn.metrics, Opening: hn.opening, Recovery: hn.recovery, ID: "ctl-X",
		})
		require.NoError(t, err)
		require.Equal(t, "ctl-X", c.ID())
	})

	// ---------- loop ----------

	e.run(t, "start() after stop() with a tick in flight never runs two loops (Minor #5)", func(t *testing.T) {
		e.insertSession(t, sessOver{State: "ACTIVE", OpensAt: i64p(time.Now().UnixMilli() - 10_000)})
		hn := e.makeController(t, 0, func(d *Deps) { d.Clock, d.Interval = wallClock, 50*time.Millisecond })
		gate := make(chan struct{})
		var active, maxActive, calls atomic.Int64
		var first atomic.Bool
		first.Store(true)
		orig := hn.c.TickOnce
		hn.c.tickFn = func(ctx context.Context) (TickReport, error) {
			calls.Add(1)
			n := active.Add(1)
			for {
				m := maxActive.Load()
				if n <= m || maxActive.CompareAndSwap(m, n) {
					break
				}
			}
			defer active.Add(-1)
			if first.CompareAndSwap(true, false) {
				<-gate
			}
			return orig(ctx)
		}
		require.NoError(t, hn.c.Start(bg))
		until(t, 2*time.Second, func() bool { return calls.Load() == 1 })
		stopping := make(chan error, 1)
		go func() {
			ctx, cancel := context.WithTimeout(bg, 5*time.Second)
			defer cancel()
			stopping <- hn.c.Stop(ctx)
		}()
		// Stop has begun (the loop is told to stop) before the restart
		until(t, time.Second, func() bool { return !hn.c.Running() })
		require.NoError(t, hn.c.Start(bg))
		time.Sleep(100 * time.Millisecond)
		require.EqualValues(t, 1, calls.Load()) // the new loop waits for the in-flight tick
		close(gate)
		require.NoError(t, <-stopping)
		calls.Store(0)
		time.Sleep(500 * time.Millisecond)
		stop(t, hn.c)
		require.EqualValues(t, 1, maxActive.Load())
		require.GreaterOrEqual(t, calls.Load(), int64(5))
		require.LessOrEqual(t, calls.Load(), int64(13)) // one loop at 50 ms ≈ 10; two would be ≈ 20
	})

	e.run(t, "a tick error is logged and counted and never kills the loop; stop() awaits the in-flight tick", func(t *testing.T) {
		e.insertSession(t, sessOver{State: "ACTIVE", OpensAt: i64p(time.Now().UnixMilli() - 10_000)})
		e.setIssued(t, 1_000_000)
		e.sst.fail(1, "Counters")
		hn := e.makeController(t, 0, func(d *Deps) { d.Clock, d.Interval = wallClock, 50*time.Millisecond })
		require.NoError(t, hn.c.Start(bg))
		until(t, 3*time.Second, func() bool { return serving(t) > 0 })
		require.EqualValues(t, 1, hn.c.ErrorCount())
		require.True(t, hn.logs.has(slog.LevelError, `(?i)tick`))

		// slow tick in flight while stopping
		gate := make(chan struct{})
		var entered atomic.Bool
		e.sst.onCounters(-1, func(orig func() (store.Counters, error)) (store.Counters, error) {
			entered.Store(true)
			<-gate
			return orig()
		})
		until(t, 2*time.Second, entered.Load)
		var stopped atomic.Bool
		var stopErr error
		var wg sync.WaitGroup
		wg.Add(1)
		go func() {
			defer wg.Done()
			ctx, cancel := context.WithTimeout(bg, 5*time.Second)
			defer cancel()
			stopErr = hn.c.Stop(ctx)
			stopped.Store(true)
		}()
		time.Sleep(100 * time.Millisecond)
		require.False(t, stopped.Load())
		close(gate)
		wg.Wait()
		require.NoError(t, stopErr)
		after := serving(t)
		time.Sleep(200 * time.Millisecond)
		require.Equal(t, after, serving(t))
	})
}

var _ adapters.MetricsProvider = (*adapters.DevMetrics)(nil)
