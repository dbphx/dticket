//go:build int

package store_test

import (
	"fmt"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/dticket/backend/internal/wr/adapters"
	"github.com/dticket/backend/internal/wr/core"
	"github.com/dticket/backend/internal/wr/store"
)

// The TS suite exercises these methods through apps/queue/test/controller; here each one is run once
// against real Redis so a wrong KEYS/ARGV order or reply parse fails in this package.

func TestOpeningJob(t *testing.T) {
	e := controllerEnv(t)
	s := e.s

	e.run(t, "seal, scan, entryStatuses, assignOpen, finishOpening, openSeal, overflow, open lock", func(t *testing.T) {
		e.patchCfg(t, "state", "PREQUEUE")
		for _, c := range []string{"a", "b", "c"} {
			e.join(t, c, nil)
		}
		seal, err := s.SealPrequeue(ctx, "L")
		require.NoError(t, err)
		require.Equal(t, &store.Seal{Base: 0, Size: 3}, seal)
		os, err := s.ReadOpenSeal(ctx)
		require.NoError(t, err)
		require.Equal(t, &store.OpenSeal{Base: 0, Size: 3}, os)

		members, err := s.ScanPreSnap(ctx)
		require.NoError(t, err)
		require.ElementsMatch(t, []string{"a", "b", "c"}, members)

		_, err = s.Leave(ctx, "b") // not leaving PRE-snap members: PRE → ABANDONED still applies
		require.NoError(t, err)
		st, err := s.EntryStatuses(ctx, []string{"a", "b", "missing"})
		require.NoError(t, err)
		require.Equal(t, []*store.EntryStatus{{Status: core.EntryPre}, {Status: core.EntryAbandoned}, nil}, st)

		assigned, skipped, err := s.AssignOpen(ctx, "L", []store.AssignOpenRow{{Cid: "a", Seq: 1}, {Cid: "b", Seq: 2}, {Cid: "c", Seq: 3}})
		require.NoError(t, err)
		require.EqualValues(t, 2, assigned)
		require.Equal(t, []string{"b"}, skipped)
		require.Equal(t, store.Entry{Seq: i64(1), Status: core.EntryWaiting}, unstamped(*e.getEntry(t, "a")))

		_, _, err = s.AssignOpen(ctx, "X", []store.AssignOpenRow{{Cid: "a", Seq: 9}})
		require.True(t, isNotLeader(err), "%v", err)

		ov, err := s.ReserveOverflow(ctx, "L", 4)
		require.NoError(t, err)
		again, err := s.ReserveOverflow(ctx, "L", 4)
		require.NoError(t, err)
		require.Equal(t, ov, again) // reserved once
		os, _ = s.ReadOpenSeal(ctx)
		require.Equal(t, ov, *os.OvBase)

		ok, err := s.FinishOpening(ctx, "L")
		require.NoError(t, err)
		require.True(t, ok)
		cfg, _ := s.ReadCfg(ctx)
		require.Equal(t, core.StateActive, cfg.State)
		require.EqualValues(t, 2, cfg.Gen)
		ok, err = s.FinishOpening(ctx, "L")
		require.NoError(t, err)
		require.False(t, ok)

		n, err := s.UnlinkKeys(ctx, "L", []string{e.k.OpenSeal, e.k.PreSnap, "wr:main:nope"})
		require.NoError(t, err)
		require.EqualValues(t, 2, n)
		os, err = s.ReadOpenSeal(ctx)
		require.NoError(t, err)
		require.Nil(t, os)
		_, err = s.UnlinkKeys(ctx, "X", []string{"k"})
		require.True(t, isNotLeader(err), "%v", err)
	})

	e.run(t, "resumeSeal: state gate, one-shot", func(t *testing.T) {
		_, err := s.ResumeSeal(ctx, "L", 0, 1)
		require.ErrorContains(t, err, "state ACTIVE")
		e.patchCfg(t, "state", "OPENING")
		e.putEntry(t, "p", store.Entry{Status: core.EntryPre})
		require.NoError(t, e.rdb.SAdd(ctx, e.k.Pre, "p").Err())
		ok, err := s.ResumeSeal(ctx, "L", 10, 5)
		require.NoError(t, err)
		require.True(t, ok)
		os, _ := s.ReadOpenSeal(ctx)
		require.Equal(t, &store.OpenSeal{Base: 10, Size: 5, Resume: true}, os)
		ok, err = s.ResumeSeal(ctx, "L", 10, 5)
		require.NoError(t, err)
		require.False(t, ok)
	})

	e.run(t, "open lock: acquire, renew, release only by the holder", func(t *testing.T) {
		ok, _ := s.AcquireOpenLock(ctx, "run1", 5*time.Second)
		require.True(t, ok)
		ok, _ = s.AcquireOpenLock(ctx, "run2", 5*time.Second)
		require.False(t, ok)
		ok, _ = s.RenewOpenLock(ctx, "run2", 9_000)
		require.False(t, ok)
		ok, _ = s.RenewOpenLock(ctx, "run1", 9_000)
		require.True(t, ok)
		require.Greater(t, e.rdb.PTTL(ctx, e.k.OpenLock).Val().Milliseconds(), int64(5_000))
		require.NoError(t, s.ReleaseOpenLock(ctx, "run2"))
		require.EqualValues(t, 1, e.rdb.Exists(ctx, e.k.OpenLock).Val())
		require.NoError(t, s.ReleaseOpenLock(ctx, "run1"))
		require.Zero(t, e.rdb.Exists(ctx, e.k.OpenLock).Val())
	})
}

func TestRecovery(t *testing.T) {
	e := controllerEnv(t)
	s := e.s

	e.run(t, "forceState, setBoot, restoreCounters + readGaps, restorePassed", func(t *testing.T) {
		gen, ok, err := s.ForceState(ctx, "L", core.StateRecovering)
		require.NoError(t, err)
		require.True(t, ok)
		require.EqualValues(t, 2, gen)
		cfg, _ := s.ReadCfg(ctx)
		require.Equal(t, core.StateRecovering, cfg.State)
		require.NoError(t, e.rdb.Del(ctx, e.k.Cfg).Err())
		_, ok, err = s.ForceState(ctx, "L", core.StateActive)
		require.NoError(t, err)
		require.False(t, ok)
		_, _, err = s.ForceState(ctx, "X", core.StateActive)
		require.True(t, isNotLeader(err), "%v", err)

		w, err := s.SetBoot(ctx, "L", "")
		require.NoError(t, err)
		require.True(t, w)
		require.NotEmpty(t, e.rdb.Get(ctx, e.k.Boot).Val())
		w, _ = s.SetBoot(ctx, "L", "fixed")
		require.True(t, w)
		require.Equal(t, "fixed", e.rdb.Get(ctx, e.k.Boot).Val())
		w, _ = s.SetBoot(ctx, "X", "other")
		require.False(t, w)

		e.setIssued(t, 3)
		old, issued, err := s.RestoreCounters(ctx, "L", store.RestoreCountersArgs{Serving: 7, ActiveClock: 9_000, CeilingFloor: 20, KnownIssued: 12})
		require.NoError(t, err)
		require.EqualValues(t, 3, old)
		require.EqualValues(t, 20, issued)
		require.Equal(t, "7", e.rdb.Get(ctx, e.k.Serving).Val())
		require.Equal(t, "9000", e.rdb.Get(ctx, e.k.ActiveClock).Val())
		gaps, err := s.ReadGaps(ctx)
		require.NoError(t, err)
		require.Equal(t, []store.Gap{{From: 13, To: 20}}, gaps)

		require.NoError(t, s.RestorePassed(ctx, "L", []store.PassedRow{{ActiveClockMs: 5_000, Serving: 4}}))
		z := e.rdb.ZRangeWithScores(ctx, e.k.Passed, 0, -1).Val()
		require.Len(t, z, 1)
		require.Equal(t, "0000000000005000", z[0].Member)
		require.EqualValues(t, 4, z[0].Score)
		require.True(t, isNotLeader(s.RestorePassed(ctx, "X", []store.PassedRow{{ActiveClockMs: 1, Serving: 1}})))
	})

	e.run(t, "restoreEntries, restoreAdmissions, restoreRevocations", func(t *testing.T) {
		now := time.Now().UnixMilli()
		n, err := s.RestoreEntries(ctx, "L", []store.RestoreTicket{
			{Cid: "w", UpdatedAtMs: now, Seq: i64(4), Status: core.EntryWaiting, FirstTryAt: i64(100)},
			{Cid: "p", UpdatedAtMs: now, Status: core.EntryPre},
		})
		require.NoError(t, err)
		require.EqualValues(t, 2, n)
		require.Equal(t, store.Entry{Seq: i64(4), Status: core.EntryWaiting, FirstTryAt: i64(100)}, unstamped(*e.getEntry(t, "w")))
		require.True(t, e.rdb.SIsMember(ctx, e.k.Pre, "p").Val())

		n, err = s.RestoreAdmissions(ctx, "L", []store.RestoreAdmission{{Cid: "w", Jti: "jw", Seq: 4, AdmExp: now + 60_000, AdmJwt: "tok", HoldsUsed: 2}})
		require.NoError(t, err)
		require.EqualValues(t, 1, n)
		require.Equal(t, float64(now+60_000), e.rdb.ZScore(ctx, e.k.Active, "jw").Val())
		en := e.getEntry(t, "w")
		require.Equal(t, core.EntryAdmitted, en.Status)
		require.Equal(t, "jw", *en.Jti)
		require.EqualValues(t, 2, en.HoldsUsed)

		require.NoError(t, s.RestoreRevocations(ctx, "L", []store.RestoreRevocation{
			{Kind: "cid", ID: "p", TtlMs: 60_000}, {Kind: "jti", ID: "jw", TtlMs: 30_000},
		}))
		require.Equal(t, core.EntryRevoked, e.getEntry(t, "p").Status)
		require.False(t, e.rdb.SIsMember(ctx, e.k.Pre, "p").Val())
		require.Greater(t, e.rdb.PTTL(ctx, e.k.RvCid("p")).Val().Milliseconds(), int64(50_000))
		require.Greater(t, e.rdb.PTTL(ctx, e.k.RvJti("jw")).Val().Milliseconds(), int64(20_000))
		require.Zero(t, e.rdb.ZCard(ctx, e.k.Active).Val())
		for _, err := range []error{
			func() error {
				_, err := s.RestoreEntries(ctx, "X", []store.RestoreTicket{{Cid: "z", Status: core.EntryPre}})
				return err
			}(),
			func() error {
				_, err := s.RestoreAdmissions(ctx, "X", []store.RestoreAdmission{{Cid: "z", Jti: "j"}})
				return err
			}(),
			s.RestoreRevocations(ctx, "X", []store.RestoreRevocation{{Kind: "cid", ID: "z", TtlMs: 1}}),
		} {
			require.True(t, isNotLeader(err), "%v", err)
		}
	})

	e.run(t, "resetForSession deletes every key but leader/openLock, then seeds cfg + boot", func(t *testing.T) {
		e.join(t, "c1", nil)
		require.NoError(t, e.rdb.Set(ctx, e.k.OpenLock, "run", 0).Err())
		require.NoError(t, e.rdb.Set(ctx, "wr:other:cfg", "keep", 0).Err())
		cfg := defaultCfg(func(c *store.WrCfg) { c.SessionID, c.Epoch, c.State = "s2", 8, core.StatePrequeue })
		ok, err := s.ResetForSession(ctx, "X", cfg)
		require.NoError(t, err)
		require.False(t, ok)
		require.EqualValues(t, 1, e.rdb.Exists(ctx, e.k.Entry("c1")).Val())

		ok, err = s.ResetForSession(ctx, "L", cfg)
		require.NoError(t, err)
		require.True(t, ok)
		require.Zero(t, e.rdb.Exists(ctx, e.k.Entry("c1"), e.k.Issued).Val())
		require.EqualValues(t, 3, e.rdb.Exists(ctx, e.k.Leader, e.k.OpenLock, "wr:other:cfg").Val())
		got, _ := s.ReadCfg(ctx)
		require.Equal(t, cfg, *got)
		require.NotEmpty(t, e.rdb.Get(ctx, e.k.Boot).Val())
	})

	e.run(t, "failover bridge: publish, take once, unreadable payload, compare-delete", func(t *testing.T) {
		ev, err := s.TakeFailoverEvent(ctx)
		require.NoError(t, err)
		require.Nil(t, ev)
		require.NoError(t, s.PublishFailoverEvent(ctx, adapters.RedisEvent{Type: "REBOOT", At: 1_700_000_000_000}))
		ttl := e.rdb.TTL(ctx, e.k.FailoverEvent).Val()
		require.Greater(t, ttl, 590*time.Second)
		require.LessOrEqual(t, ttl, 600*time.Second)
		ev, err = s.TakeFailoverEvent(ctx)
		require.NoError(t, err)
		require.Equal(t, &adapters.RedisEvent{Type: "REBOOT", At: 1_700_000_000_000}, ev)
		ev, _ = s.TakeFailoverEvent(ctx)
		require.Nil(t, ev)

		require.NoError(t, e.rdb.Set(ctx, e.k.FailoverEvent, "not json", 0).Err())
		ev, err = s.TakeFailoverEvent(ctx)
		require.NoError(t, err)
		require.Equal(t, "FAILOVER", ev.Type)
		require.NotZero(t, ev.At)

		require.NoError(t, e.rdb.Set(ctx, e.k.FailoverEvent, "new", 0).Err())
		ok, err := s.ClearFailoverEvent(ctx, "old")
		require.NoError(t, err)
		require.False(t, ok)
		require.EqualValues(t, 1, e.rdb.Exists(ctx, e.k.FailoverEvent).Val())
	})

	e.run(t, "maxWriterLagMs ignores stale, malformed and non-finite fields; redisTimeMs; preCount; statsFieldWindow", func(t *testing.T) {
		now := time.Now().UnixMilli()
		require.NoError(t, e.rdb.HSet(ctx, e.k.WriterLag, "a", fmt.Sprintf("120:%d", now), "b", fmt.Sprintf("900:%d", now-60_000), "c", "bad", "d", fmt.Sprintf("40:%d", now),
			"e", fmt.Sprintf("NaN:%d", now), "f", fmt.Sprintf("Infinity:%d", now), "g", "50000:NaN").Err())
		lag, err := s.MaxWriterLagMs(ctx, now, store.WriterLagStaleMs)
		require.NoError(t, err)
		require.EqualValues(t, 120, lag)

		rt, err := s.RedisTimeMs(ctx)
		require.NoError(t, err)
		require.InDelta(t, now, rt, 5_000)

		require.NoError(t, e.rdb.SAdd(ctx, e.k.Pre, "x", "y").Err())
		n, err := s.PreCount(ctx)
		require.NoError(t, err)
		require.EqualValues(t, 2, n)

		require.NoError(t, e.rdb.HSet(ctx, e.k.Stats(50), "statusOrigin", "3").Err())
		require.NoError(t, e.rdb.HSet(ctx, e.k.Stats(52), "statusOrigin", "4").Err())
		sum, err := s.StatsFieldWindow(ctx, "statusOrigin", 50, 52)
		require.NoError(t, err)
		require.EqualValues(t, 7, sum)
	})
}
