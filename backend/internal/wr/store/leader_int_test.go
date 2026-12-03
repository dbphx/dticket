//go:build int

package store_test

import (
	"errors"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/dticket/backend/internal/wr/core"
	"github.com/dticket/backend/internal/wr/store"
)

func TestLeaderLock(t *testing.T) {
	e := startEnv(t)
	s := e.s

	e.run(t, "leader: only holder can renew; advance with wrong leaderId is rejected", func(t *testing.T) {
		ok, _ := s.AcquireLeader(ctx, "A", 5*time.Second)
		require.True(t, ok)
		ok, _ = s.AcquireLeader(ctx, "B", 5*time.Second)
		require.False(t, ok)
		ok, _ = s.RenewLeader(ctx, "B", 5_000)
		require.False(t, ok)
		ok, _ = s.RenewLeader(ctx, "A", 8_000)
		require.True(t, ok)
		require.Greater(t, e.rdb.PTTL(ctx, e.k.Leader).Val().Milliseconds(), int64(5_000))
		require.Equal(t, "A", e.rdb.Get(ctx, e.k.Leader).Val())

		e.setIssued(t, 100)
		_, _, err := s.Advance(ctx, "B", 10, 1_000, true, false)
		require.True(t, errors.Is(err, store.ErrNotLeader), "%v", err)
		_, err = s.SealPrequeue(ctx, "B")
		require.True(t, errors.Is(err, store.ErrNotLeader), "%v", err)
		ok, err = s.WriteCfg(ctx, defaultCfg(func(c *store.WrCfg) { c.Rate = 1 }), "B")
		require.NoError(t, err)
		require.False(t, ok)
		require.Zero(t, e.rdb.Exists(ctx, e.k.Serving).Val())
		require.Zero(t, e.rdb.Exists(ctx, e.k.ActiveClock).Val())
		cfg, err := s.ReadCfg(ctx)
		require.NoError(t, err)
		require.EqualValues(t, 70, cfg.Rate)

		sv, ac := e.advance(t, "A", 10, 1_000, true)
		require.Equal(t, [2]int64{10, 1_000}, [2]int64{sv, ac})
	})

	e.run(t, "lock expires and can then be taken by another instance", func(t *testing.T) {
		ok, _ := s.AcquireLeader(ctx, "A", 50*time.Millisecond)
		require.True(t, ok)
		time.Sleep(120 * time.Millisecond)
		ok, _ = s.RenewLeader(ctx, "A", 5_000)
		require.False(t, ok)
		ok, _ = s.AcquireLeader(ctx, "B", 5*time.Second)
		require.True(t, ok)
		ok, _ = s.RenewLeader(ctx, "A", 5_000)
		require.False(t, ok)
	})
}

func TestCfg(t *testing.T) {
	e := startEnv(t)
	s := e.s

	e.run(t, "WriteCfg (leader-gated) and ReadCfg round-trip every field", func(t *testing.T) {
		require.NoError(t, e.rdb.Del(ctx, e.k.Cfg).Err())
		cfg, err := s.ReadCfg(ctx)
		require.NoError(t, err)
		require.Nil(t, cfg)
		e.leader(t, "A", 5*time.Second)
		want := defaultCfg(func(c *store.WrCfg) {
			c.State, c.HardPause, c.BrakeFactor, c.RequirePhoneVerified = core.StatePaused, true, 0.49, false
			c.TurnstileMode, c.MessageVi, c.MessageEn = "strict", str("Hạng GA đã hết vé."), str("GA is sold out.")
			c.ClosesAt, c.Version, c.Gen = i64(1_763_650_000_000), 12, 3
		})
		ok, err := s.WriteCfg(ctx, want, "A")
		require.NoError(t, err)
		require.True(t, ok)
		got, err := s.ReadCfg(ctx)
		require.NoError(t, err)
		require.Equal(t, want, *got)
		ok, err = s.WriteCfg(ctx, defaultCfg(), "A")
		require.NoError(t, err)
		require.True(t, ok)
		got, err = s.ReadCfg(ctx)
		require.NoError(t, err)
		require.Equal(t, defaultCfg(), *got)
	})
}

func TestAdvance(t *testing.T) {
	e := startEnv(t)
	s := e.s
	e.before = func(t *testing.T) { e.leader(t, "L", 10*time.Second) }

	e.run(t, "clamps N to issued, counts called, records passed with activeClock member", func(t *testing.T) {
		e.setIssued(t, 25)
		sec := e.redisSec(t)
		check := func(step, dt int64, counting bool, wantServing, wantClock int64) {
			t.Helper()
			sv, ac := e.advance(t, "L", step, dt, counting)
			require.Equal(t, [2]int64{wantServing, wantClock}, [2]int64{sv, ac})
		}
		check(10, 1_000, true, 10, 1_000)
		check(10, 1_000, false, 20, 1_000)
		check(10, 1_000, true, 25, 2_000)
		check(10, 1_000, true, 25, 3_000)
		// member format: zero-padded activeClock ms so equal-N ties sort by time
		z := e.rdb.ZRangeWithScores(ctx, e.k.Passed, 0, -1).Val()
		type ms struct {
			m string
			s float64
		}
		var got []ms
		for _, x := range z {
			got = append(got, ms{x.Member.(string), x.Score})
		}
		require.Equal(t, []ms{{"0000000000001000", 20}, {"0000000000002000", 25}, {"0000000000003000", 25}}, got)
		w, err := s.StatsWindow(ctx, sec-2, sec+2)
		require.NoError(t, err)
		require.EqualValues(t, 25, w["called"])
	})

	e.run(t, "trims passed to the last 7200 ticks", func(t *testing.T) {
		e.setIssued(t, 1_000_000)
		errs := make(chan error, 7300)
		for i := 0; i < 7300; i++ {
			go func() {
				_, _, err := s.Advance(ctx, "L", 1, 1_000, true, false)
				errs <- err
			}()
		}
		for i := 0; i < 7300; i++ {
			require.NoError(t, <-errs)
		}
		require.EqualValues(t, 7200, e.rdb.ZCard(ctx, e.k.Passed).Val())
		z := e.rdb.ZRangeWithScores(ctx, e.k.Passed, 0, 0).Val()
		require.Equal(t, "0000000000101000", z[0].Member)
		require.EqualValues(t, 101, z[0].Score)
	})
}

func TestSealPrequeue(t *testing.T) {
	e := startEnv(t)
	s := e.s
	e.before = func(t *testing.T) {
		e.leader(t, "L", 10*time.Second)
		e.patchCfg(t, "state", "PREQUEUE")
	}

	e.run(t, "atomically sets OPENING, reserves a block of seqs and snapshots pre; idempotent", func(t *testing.T) {
		e.setIssued(t, 5)
		for _, c := range []string{"a", "b", "c"} {
			e.join(t, c, nil)
		}
		seal, err := s.SealPrequeue(ctx, "L")
		require.NoError(t, err)
		require.Equal(t, &store.Seal{Base: 5, Size: 3}, seal)
		cfg, _ := s.ReadCfg(ctx)
		require.Equal(t, core.StateOpening, cfg.State)
		require.Equal(t, "8", e.rdb.Get(ctx, e.k.Issued).Val())
		require.Zero(t, e.rdb.Exists(ctx, e.k.Pre).Val())
		snap := e.rdb.SMembers(ctx, e.k.PreSnap).Val()
		require.ElementsMatch(t, []string{"a", "b", "c"}, snap)
		// newcomers get numbers after the whole pre-queue block
		require.EqualValues(t, 9, seqOf(t, e.join(t, "d", nil)))
		// re-run after a crash: nothing changes
		seal, err = s.SealPrequeue(ctx, "L")
		require.NoError(t, err)
		require.Nil(t, seal)
		require.Equal(t, "9", e.rdb.Get(ctx, e.k.Issued).Val())
		// pre-queue members reloading still see their PRE record
		r := e.join(t, "a", nil)
		require.Equal(t, store.JoinExisting, r.Kind)
		require.Equal(t, store.Entry{Status: core.EntryPre}, unstamped(*r.Entry))
	})

	e.run(t, "empty pre-queue: {base, size: 0}, no rename", func(t *testing.T) {
		e.setIssued(t, 7)
		seal, err := s.SealPrequeue(ctx, "L")
		require.NoError(t, err)
		require.Equal(t, &store.Seal{Base: 7, Size: 0}, seal)
		require.Zero(t, e.rdb.Exists(ctx, e.k.PreSnap).Val())
		cfg, _ := s.ReadCfg(ctx)
		require.Equal(t, core.StateOpening, cfg.State)
		require.Equal(t, "7", e.rdb.Get(ctx, e.k.Issued).Val())
	})

	e.run(t, "refuses to move a running queue back to OPENING", func(t *testing.T) {
		e.patchCfg(t, "state", "ACTIVE")
		_, err := s.SealPrequeue(ctx, "L")
		require.ErrorContains(t, err, "state")
		cfg, _ := s.ReadCfg(ctx)
		require.Equal(t, core.StateActive, cfg.State)
	})
}

func TestStatsWindow(t *testing.T) {
	e := startEnv(t)
	s := e.s

	e.run(t, "sums every field across stats:{sec} keys in [from, to]", func(t *testing.T) {
		require.NoError(t, e.rdb.HSet(ctx, e.k.Stats(100), "joins", "2", "called", "5", "redeems", "1").Err())
		require.NoError(t, e.rdb.HSet(ctx, e.k.Stats(101), "joins", "3", "hold429", "4").Err())
		require.NoError(t, e.rdb.HSet(ctx, e.k.Stats(102), "joins", "100").Err())
		w, err := s.StatsWindow(ctx, 100, 101)
		require.NoError(t, err)
		require.Equal(t, map[store.StatsField]int64{
			"joins": 5, "called": 5, "redeems": 1, "redeem429": 0, "abandons": 0, "holds": 0, "hold429": 4, "arrivals": 0,
		}, w)
	})

	e.run(t, "join counts joins for new entries only", func(t *testing.T) {
		sec := e.redisSec(t)
		e.join(t, "c1", nil)
		e.join(t, "c1", nil)
		e.join(t, "c2", nil)
		w, err := s.StatsWindow(ctx, sec-2, sec+2)
		require.NoError(t, err)
		require.EqualValues(t, 2, w["joins"])
	})
}
