//go:build int

package guard

// §7.9 step 1: StateResolver (port of test/state.int.test.ts). One test per branch; it must never answer
// OFF when it cannot be sure.

import (
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/redis/go-redis/v9"
	"github.com/stretchr/testify/require"

	"github.com/dticket/backend/internal/wr/core"
)

func TestState(t *testing.T) {
	e := startEnv(t)
	resolver := func(rdb redis.UniversalClient, pool *pgxpool.Pool, c *fakeClock) (*StateResolver, *fakeClock) {
		if rdb == nil {
			rdb = e.rdb
		}
		if pool == nil {
			pool = e.pool
		}
		if c == nil {
			c = newFakeClock()
		}
		return NewStateResolver(StateResolverOptions{Redis: rdb, Pool: pool, Directory: e.dirOf(pool), Now: c.Now, Cache: time.Second, PgCache: 5 * time.Second,
			RedisTimeout: 300 * time.Millisecond}), c
	}
	state := func(t *testing.T, s *StateResolver) core.WrState {
		t.Helper()
		st, err := s.State(bg)
		require.NoError(t, err)
		return st
	}
	snap := func(t *testing.T, s *StateResolver) StateSnapshot {
		t.Helper()
		sn, err := s.Snapshot(bg)
		require.NoError(t, err)
		return sn
	}
	run := func(name string, f func(t *testing.T)) {
		t.Run(name, func(t *testing.T) { e.reset(t); f(t) })
	}

	// ---------- Redis reachable ----------
	run("cfg ACTIVE → ACTIVE with the cfg epoch and hold parameters", func(t *testing.T) {
		e.seedLive(t, liveOpts{epoch: i64(9), holdBudget: intp(4), holdRate: intp(80)})
		s, _ := resolver(nil, nil, nil)
		require.Equal(t, core.StateActive, state(t, s))
		sn := snap(t, s)
		require.Equal(t, core.StateActive, sn.State)
		require.Equal(t, int64(9), *sn.Epoch)
		require.Equal(t, 4.0, sn.HoldBudget)
		require.Equal(t, 80.0, sn.HoldRate)
		require.Equal(t, SourceRedis, sn.Source)
	})
	run("cfg OFF → OFF (the only Redis-side way to get OFF)", func(t *testing.T) {
		e.seedLive(t, liveOpts{state: "OFF"})
		s, _ := resolver(nil, nil, nil)
		require.Equal(t, core.StateOff, state(t, s))
	})
	run("caches the cfg state for 1 s in process", func(t *testing.T) {
		e.seedLive(t, liveOpts{})
		s, c := resolver(nil, nil, nil)
		require.Equal(t, core.StateActive, state(t, s))
		require.NoError(t, e.rdb.HSet(bg, k.Cfg, "state", "OFF").Err())
		c.AddMs(900)
		require.Equal(t, core.StateActive, state(t, s))
		c.AddMs(200)
		require.Equal(t, core.StateOff, state(t, s))
	})
	run("cfg missing while PG has a live session past prequeue_at → gated (ACTIVE), epoch from PG", func(t *testing.T) {
		e.seedLive(t, liveOpts{noRedisCfg: true, epoch: i64(12), pgState: "PREQUEUE"})
		s, _ := resolver(nil, nil, nil)
		sn := snap(t, s)
		require.Equal(t, core.StateActive, sn.State)
		require.Equal(t, int64(12), *sn.Epoch)
		require.Equal(t, SourcePG, sn.Source)
	})
	run("cfg missing and PG has no live session (none / ENDED / prequeue_at in the future) → OFF", func(t *testing.T) {
		s, _ := resolver(nil, nil, nil)
		require.Equal(t, core.StateOff, state(t, s))
		e.seedLive(t, liveOpts{noRedisCfg: true, pgState: "ENDED"})
		s, _ = resolver(nil, nil, nil)
		require.Equal(t, core.StateOff, state(t, s))
		future := time.Now().Add(time.Hour)
		e.seedLive(t, liveOpts{noRedisCfg: true, epoch: i64(8), pgState: "SCHEDULED", prequeueAt: &future})
		s, _ = resolver(nil, nil, nil)
		require.Equal(t, core.StateOff, state(t, s))
	})
	run("cfg missing and PG unreachable → gated, never OFF", func(t *testing.T) {
		s, _ := resolver(nil, deadPG(t), nil)
		require.NotEqual(t, core.StateOff, state(t, s))
	})

	// ---------- Redis unreachable ----------
	run("after a successful read: keeps the last gated state past the 1 s cache", func(t *testing.T) {
		e.seedLive(t, liveOpts{epoch: i64(7)})
		rdb := e.killableRedis(t)
		s, c := resolver(rdb, nil, nil)
		require.Equal(t, core.StateActive, state(t, s))
		require.NoError(t, rdb.Close())
		// even if the session ends in PG, a gated last-known state is kept while Redis is down
		_, err := e.pool.Exec(bg, `UPDATE waiting_room_session SET state = 'ENDED'`)
		require.NoError(t, err)
		c.AddMs(5_000)
		sn := snap(t, s)
		require.Equal(t, core.StateActive, sn.State)
		require.Equal(t, int64(7), *sn.Epoch)
		require.Equal(t, SourceLast, sn.Source)
	})
	run("after a successful read of OFF: only OFF again if PG confirms there is no live session", func(t *testing.T) {
		e.seedLive(t, liveOpts{state: "OFF"})
		rdb := e.killableRedis(t)
		s, c := resolver(rdb, nil, nil)
		require.Equal(t, core.StateOff, state(t, s))
		require.NoError(t, rdb.Close())
		c.AddMs(1_100)
		require.Equal(t, core.StateActive, state(t, s)) // PG still has the live session seeded above
		_, err := e.pool.Exec(bg, `UPDATE waiting_room_session SET state = 'ENDED'`)
		require.NoError(t, err)
		c.AddMs(5_100)
		require.Equal(t, core.StateOff, state(t, s))
	})
	run("never read cfg + live PG session → ACTIVE; the PG answer is cached for 5 s", func(t *testing.T) {
		e.seedLive(t, liveOpts{noRedisCfg: true, epoch: i64(21)})
		s, c := resolver(deadRedis(t), nil, nil)
		sn := snap(t, s)
		require.Equal(t, core.StateActive, sn.State)
		require.Equal(t, int64(21), *sn.Epoch)
		require.Equal(t, SourcePG, sn.Source)
		_, err := e.pool.Exec(bg, `UPDATE waiting_room_session SET state = 'ENDED'`)
		require.NoError(t, err)
		c.AddMs(4_900)
		require.Equal(t, core.StateActive, state(t, s)) // PG answer still cached
		c.AddMs(1_100)                                  // past both the 1 s state cache and the 5 s PG cache
		require.Equal(t, core.StateOff, state(t, s))
	})
	run("never read cfg + no live PG session → OFF", func(t *testing.T) {
		s, _ := resolver(deadRedis(t), nil, nil)
		require.Equal(t, core.StateOff, state(t, s))
	})
	run("never read cfg + PG unreachable → gated, never OFF", func(t *testing.T) {
		s, _ := resolver(deadRedis(t), deadPG(t), nil)
		sn := snap(t, s)
		require.NotEqual(t, core.StateOff, sn.State)
		require.Equal(t, SourceUnknown, sn.Source)
		require.Nil(t, sn.Epoch)
	})
	run("while Redis is down the epoch comes from the PG live session (5 s cache)", func(t *testing.T) {
		e.seedLive(t, liveOpts{epoch: i64(7)})
		rdb := e.killableRedis(t)
		s, c := resolver(rdb, nil, nil)
		state(t, s)
		require.NoError(t, rdb.Close())
		_, err := e.pool.Exec(bg, `UPDATE waiting_room_session SET epoch = 8`)
		require.NoError(t, err)
		c.AddMs(1_100)
		require.Equal(t, int64(8), *snap(t, s).Epoch)
	})

	// ---------- slow cfg read: same fallback as down (§7.9 step 1), result not cached ----------
	pause := func(t *testing.T) time.Time {
		t.Helper()
		require.NoError(t, clientOf(t, e.redisURL).Do(bg, "CLIENT", "PAUSE", "1000").Err())
		return time.Now()
	}
	afterPause := func(start time.Time) { time.Sleep(time.Until(start.Add(1_100 * time.Millisecond))) }
	run("slow cfg read, room OFF (cfg OFF, no live PG session) → OFF from PG: the request passes", func(t *testing.T) {
		e.seedLive(t, liveOpts{state: "OFF"})
		_, err := e.pool.Exec(bg, `UPDATE waiting_room_session SET state = 'ENDED'`)
		require.NoError(t, err)
		rdb := e.killableRedis(t)
		s, c := resolver(rdb, nil, nil)
		require.Equal(t, core.StateOff, state(t, s))
		c.AddMs(1_100)
		g := New(Deps{Redis: rdb, Pool: e.pool, Directory: e.dirOf(e.pool), JwksURL: e.issuer.jwksURL, ApiTaskCount: 1, Tuning: noCache()})
		start := pause(t)
		sn := snap(t, s)
		require.Equal(t, core.StateOff, sn.State)
		require.Equal(t, SourcePG, sn.Source)
		// the guard: no token, Redis paused, room OFF → passes (not INVENTORY_BUSY)
		require.NoError(t, g.Check(bg, req("", ""), "c1"))
		afterPause(start)
	})
	run("slow cfg read, room ACTIVE → last known state keeps gating; the slow result is not cached", func(t *testing.T) {
		e.seedLive(t, liveOpts{epoch: i64(7)})
		rdb := e.killableRedis(t)
		s, c := resolver(rdb, nil, nil)
		require.Equal(t, SourceRedis, snap(t, s).Source)
		c.AddMs(1_100)
		start := pause(t)
		sn := snap(t, s)
		require.Equal(t, core.StateActive, sn.State)
		require.Equal(t, SourceLast, sn.Source)
		require.Equal(t, int64(7), *sn.Epoch)
		afterPause(start)
		// same fake time (inside the 1 s cache window): a cached slow result would still say "last"
		require.Equal(t, SourceRedis, snap(t, s).Source)
	})
	run("slow cfg read before any read, room ACTIVE in PG → gated from PG", func(t *testing.T) {
		e.seedLive(t, liveOpts{epoch: i64(9)})
		rdb := e.killableRedis(t)
		s, _ := resolver(rdb, nil, nil)
		start := pause(t)
		sn := snap(t, s)
		require.Equal(t, core.StateActive, sn.State)
		require.Equal(t, SourcePG, sn.Source)
		require.Equal(t, int64(9), *sn.Epoch)
		afterPause(start)
	})
}
