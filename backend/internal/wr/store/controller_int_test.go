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

// Store methods added for the controller: Counters, PruneActive, SetCeiling, WriteStatus,
// ReadEntryHoldsUsed, BootExists. Every write is leader-gated inside Lua (§9.2).

func controllerEnv(t *testing.T) *env {
	e := startEnv(t)
	e.before = func(t *testing.T) {
		e.setCfg(t, 500)
		e.leader(t, "L", 10*time.Second)
	}
	return e
}

func isNotLeader(err error) bool { return errors.Is(err, store.ErrNotLeader) }

func TestControllerStore(t *testing.T) {
	e := controllerEnv(t)
	s := e.s

	e.run(t, "counters: returns issued/serving/ceiling/activeClock and counts only live active members", func(t *testing.T) {
		c, err := s.Counters(ctx)
		require.NoError(t, err)
		require.Equal(t, store.Counters{Ceiling: 500}, c)
		e.setIssued(t, 42)
		e.setServing(t, 17)
		e.setActiveClock(t, 9_000)
		now := e.redisNowMs(t)
		require.NoError(t, e.rdb.ZAdd(ctx, e.k.Active, zm(now-1_000, "expired"), zm(now+60_000, "live1"), zm(now+120_000, "live2")).Err())
		c, err = s.Counters(ctx)
		require.NoError(t, err)
		require.Equal(t, store.Counters{Issued: 42, Serving: 17, Ceiling: 500, ActiveClock: 9_000, ActiveCount: 2}, c)
	})

	e.run(t, "pruneActive removes expired members for the leader only", func(t *testing.T) {
		now := e.redisNowMs(t)
		require.NoError(t, e.rdb.ZAdd(ctx, e.k.Active, zm(now-1_000, "old"), zm(now+60_000, "live")).Err())
		_, err := s.PruneActive(ctx, "X")
		require.True(t, isNotLeader(err), "%v", err)
		require.EqualValues(t, 2, e.rdb.ZCard(ctx, e.k.Active).Val())
		n, err := s.PruneActive(ctx, "L")
		require.NoError(t, err)
		require.EqualValues(t, 1, n)
		require.Equal(t, []string{"live"}, e.rdb.ZRange(ctx, e.k.Active, 0, -1).Val())
	})

	e.run(t, "setCeiling only raises, only for the leader", func(t *testing.T) {
		_, err := s.SetCeiling(ctx, "X", 9_000)
		require.True(t, isNotLeader(err), "%v", err)
		require.Equal(t, "500", e.rdb.Get(ctx, e.k.Ceiling).Val())
		v, err := s.SetCeiling(ctx, "L", 50_500)
		require.NoError(t, err)
		require.EqualValues(t, 50_500, v)
		v, err = s.SetCeiling(ctx, "L", 100)
		require.NoError(t, err)
		require.EqualValues(t, 50_500, v)
		require.Equal(t, "50500", e.rdb.Get(ctx, e.k.Ceiling).Val())
		require.NoError(t, e.rdb.Del(ctx, e.k.Ceiling).Err())
		v, err = s.SetCeiling(ctx, "L", 7)
		require.NoError(t, err)
		require.EqualValues(t, 7, v)
	})

	e.run(t, "writeStatus stores the JSON for the leader only", func(t *testing.T) {
		ok, err := s.WriteStatus(ctx, "X", `{"a":1}`)
		require.NoError(t, err)
		require.False(t, ok)
		require.Zero(t, e.rdb.Exists(ctx, e.k.Status).Val())
		ok, err = s.WriteStatus(ctx, "L", `{"a":2}`)
		require.NoError(t, err)
		require.True(t, ok)
		require.Equal(t, `{"a":2}`, e.rdb.Get(ctx, e.k.Status).Val())
		v, found, err := s.ReadStatus(ctx)
		require.NoError(t, err)
		require.True(t, found)
		require.Equal(t, `{"a":2}`, v)
	})

	e.run(t, "readEntryHoldsUsed returns jti + holdsUsed per cid in order, nil for missing entries", func(t *testing.T) {
		e.putEntry(t, "a", store.Entry{Status: core.EntryAdmitted, Jti: str("j-a"), HoldsUsed: 3})
		e.putEntry(t, "b", store.Entry{Status: core.EntryAdmitted, Jti: str("j-b")})
		got, err := s.ReadEntryHoldsUsed(ctx, []string{"b", "missing", "a"})
		require.NoError(t, err)
		require.Equal(t, []*store.HoldsUsed{{Jti: str("j-b")}, nil, {Jti: str("j-a"), HoldsUsed: 3}}, got)
		got, err = s.ReadEntryHoldsUsed(ctx, nil)
		require.NoError(t, err)
		require.Empty(t, got)
	})

	e.run(t, "bootExists reflects the boot key", func(t *testing.T) {
		ok, err := s.BootExists(ctx)
		require.NoError(t, err)
		require.False(t, ok)
		require.NoError(t, e.rdb.Set(ctx, e.k.Boot, "x", 0).Err())
		ok, err = s.BootExists(ctx)
		require.NoError(t, err)
		require.True(t, ok)
	})

	e.run(t, "cfg autoBrake round-trips and defaults to true when the field is absent", func(t *testing.T) {
		ok, err := s.WriteCfg(ctx, defaultCfg(func(c *store.WrCfg) { c.AutoBrake = false }), "L")
		require.NoError(t, err)
		require.True(t, ok)
		cfg, _ := s.ReadCfg(ctx)
		require.False(t, cfg.AutoBrake)
		require.NoError(t, e.rdb.HDel(ctx, e.k.Cfg, "autoBrake").Err())
		cfg, _ = s.ReadCfg(ctx)
		require.True(t, cfg.AutoBrake)
	})

	e.run(t, "patchCfg HSETs only the given fields, leader-gated", func(t *testing.T) {
		e.patchCfg(t, "state", "OPENING", "gen", "4")
		ok, err := s.PatchCfg(ctx, "L", store.CfgPatch{
			BrakeFactor: store.Ptr(0.3), HardPause: store.Ptr(true), MessageVi: store.Null[string](), ClosesAt: store.Some(int64(123)),
		})
		require.NoError(t, err)
		require.True(t, ok)
		cfg, _ := s.ReadCfg(ctx)
		require.Equal(t, defaultCfg(func(c *store.WrCfg) {
			c.State, c.Gen, c.BrakeFactor, c.HardPause, c.ClosesAt = core.StateOpening, 4, 0.3, true, i64(123)
		}), *cfg)
		ok, err = s.PatchCfg(ctx, "X", store.CfgPatch{BrakeFactor: store.Ptr(0.9)})
		require.NoError(t, err)
		require.False(t, ok)
		cfg, _ = s.ReadCfg(ctx)
		require.Equal(t, 0.3, cfg.BrakeFactor)
		ok, err = s.PatchCfg(ctx, "L", store.CfgPatch{})
		require.NoError(t, err)
		require.True(t, ok)
	})

	// The TS runtime check "state/gen/epoch are not patchable" is a compile-time guarantee in Go
	// (CfgPatch has no such fields); this checks every field CfgPatch has leaves them alone and
	// that a Null patch writes ''.
	e.run(t, "patchCfg with every field set never touches state, gen and epoch; null writes empty", func(t *testing.T) {
		p := store.CfgPatch{
			SessionID: str("s9"), Version: i64(9), Rate: store.Ptr(9.5), Burst: store.Ptr(19.0), MaxActive: i64(9),
			HoldRate: store.Ptr(9.0), HoldBudget: i64(9), AdmissionTtlS: i64(9), RedeemWindowS: i64(9),
			BrakeFactor: store.Ptr(0.25), HardPause: store.Ptr(true), AutoBrake: store.Ptr(false),
			RequirePhoneVerified: store.Ptr(false), TurnstileMode: str("strict"),
			MessageVi: store.Some("vi"), MessageEn: store.Null[string](), OpensAt: i64(9), PrequeueAt: i64(9),
			ClosesAt: store.Some(int64(9)), AutoHardPausedAt: store.Null[int64](),
		}
		ok, err := s.PatchCfg(ctx, "L", p)
		require.NoError(t, err)
		require.True(t, ok)
		cfg, _ := s.ReadCfg(ctx)
		require.Equal(t, store.WrCfg{
			State: core.StateActive, SessionID: "s9", Epoch: 7, Gen: 1, Version: 9, Rate: 9.5, Burst: 19, MaxActive: 9,
			HoldRate: 9, HoldBudget: 9, AdmissionTtlS: 9, RedeemWindowS: 9, BrakeFactor: 0.25, HardPause: true,
			AutoBrake: false, RequirePhoneVerified: false, TurnstileMode: "strict", MessageVi: str("vi"),
			OpensAt: 9, PrequeueAt: 9, ClosesAt: i64(9),
		}, *cfg)
	})

	e.run(t, "patchCfg does not create a partial cfg when cfg is missing", func(t *testing.T) {
		require.NoError(t, e.rdb.Del(ctx, e.k.Cfg).Err())
		ok, err := s.PatchCfg(ctx, "L", store.CfgPatch{BrakeFactor: store.Ptr(0.5)})
		require.NoError(t, err)
		require.False(t, ok)
		require.Zero(t, e.rdb.Exists(ctx, e.k.Cfg).Val())
	})

	e.run(t, "transition moves state only when the current state equals from; applies extra fields", func(t *testing.T) {
		ok, err := s.Transition(ctx, "L", core.StatePrequeue, core.StateOpening, store.CfgPatch{})
		require.NoError(t, err)
		require.False(t, ok)
		cfg, _ := s.ReadCfg(ctx)
		require.Equal(t, core.StateActive, cfg.State)
		ok, err = s.Transition(ctx, "L", core.StateActive, core.StateDraining, store.CfgPatch{HardPause: store.Ptr(true)})
		require.NoError(t, err)
		require.True(t, ok)
		cfg, _ = s.ReadCfg(ctx)
		require.Equal(t, defaultCfg(func(c *store.WrCfg) { c.State, c.HardPause = core.StateDraining, true }), *cfg)
	})

	e.run(t, "transition returns ErrNotLeader for a non-leader and leaves state alone", func(t *testing.T) {
		_, err := s.Transition(ctx, "X", core.StateActive, core.StateDraining, store.CfgPatch{})
		require.True(t, isNotLeader(err), "%v", err)
		cfg, _ := s.ReadCfg(ctx)
		require.Equal(t, core.StateActive, cfg.State)
	})

	e.run(t, "transition fails when cfg is missing", func(t *testing.T) {
		require.NoError(t, e.rdb.Del(ctx, e.k.Cfg).Err())
		ok, err := s.Transition(ctx, "L", core.StateActive, core.StateDraining, store.CfgPatch{})
		require.NoError(t, err)
		require.False(t, ok)
		require.Zero(t, e.rdb.Exists(ctx, e.k.Cfg).Val())
	})
}
