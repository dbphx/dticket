//go:build int

package store_test

import (
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/dticket/backend/internal/wr/core"
	"github.com/dticket/backend/internal/wr/store"
)

func TestJoin(t *testing.T) {
	e := startEnv(t)
	s := e.s

	e.run(t, "W3: 1000 concurrent joins for same cid yield one seq", func(t *testing.T) {
		const n = 1000
		res := make([]store.JoinOutcome, n)
		var wg sync.WaitGroup
		for i := 0; i < n; i++ {
			wg.Add(1)
			go func() {
				defer wg.Done()
				r, err := s.Join(ctx, "c1", nil)
				if err == nil {
					res[i] = r
				}
			}()
		}
		wg.Wait()
		seqs, news := map[int64]bool{}, 0
		for _, r := range res {
			require.NotNil(t, r.Entry)
			seqs[*r.Entry.Seq] = true
			if r.Kind == store.JoinNew {
				news++
			}
		}
		require.Len(t, seqs, 1)
		require.Equal(t, 1, news)
		require.Equal(t, "1", e.rdb.Get(ctx, e.k.Issued).Val())
	})

	e.run(t, "W4a: leave then join with old ticket gives new, larger seq", func(t *testing.T) {
		a := e.join(t, "c1", nil)
		e.join(t, "c2", nil)
		_, err := s.Leave(ctx, "c1")
		require.NoError(t, err)
		b := e.join(t, "c1", i64(seqOf(t, a)))
		require.Equal(t, store.JoinNew, b.Kind)
		require.Greater(t, seqOf(t, b), seqOf(t, a))
	})

	e.run(t, "W4b: revoked cid cannot rejoin", func(t *testing.T) {
		e.join(t, "c1", nil)
		e.revokeCid(t, "c1")
		require.Equal(t, store.JoinOutcome{Kind: store.JoinRevoked}, e.join(t, "c1", i64(1)))
		require.Equal(t, store.JoinOutcome{Kind: store.JoinRevoked}, e.join(t, "c1", nil))
		// status REVOKED without the rvc key is also final
		e.putEntry(t, "c2", store.Entry{Seq: i64(9), Status: core.EntryRevoked})
		require.Equal(t, store.JoinOutcome{Kind: store.JoinRevoked}, e.join(t, "c2", i64(9)))
		require.Equal(t, "1", e.rdb.Get(ctx, e.k.Issued).Val())
	})

	e.run(t, "rvc key + missing entry + ticketSeq is REVOKED (branch 1 beats branch 4)", func(t *testing.T) {
		e.revokeCid(t, "c9")
		require.Zero(t, e.rdb.Exists(ctx, e.k.Entry("c9")).Val())
		require.Equal(t, store.JoinOutcome{Kind: store.JoinRevoked}, e.join(t, "c9", i64(42)))
		require.Zero(t, e.rdb.Exists(ctx, e.k.Entry("c9")).Val())
	})

	e.run(t, "revokeCustomer (non-leader Lua): rvc 24 h, entry REVOKED, own jti out of active, rv:{jti} for its lifetime", func(t *testing.T) {
		now := time.Now().UnixMilli()
		e.putEntry(t, "c1", store.Entry{Seq: i64(3), Status: core.EntryAdmitted, Jti: str("j1"), AdmExp: i64(now + 300_000), AdmJwt: str("x")})
		require.NoError(t, e.rdb.ZAdd(ctx, e.k.Active, zm(now+300_000, "j1"), zm(now+300_000, "j-other")).Err())
		require.NoError(t, e.rdb.SAdd(ctx, e.k.Pre, "c1").Err())
		require.NoError(t, s.RevokeCustomer(ctx, "c1", []store.RevokedJti{{Jti: "j-pg", TtlMs: 120_000}}))
		require.Equal(t, core.EntryRevoked, e.getEntry(t, "c1").Status)
		require.Greater(t, e.rdb.PTTL(ctx, e.k.RvCid("c1")).Val().Milliseconds(), int64(86_000_000))
		require.Equal(t, []string{"j-other"}, e.rdb.ZRange(ctx, e.k.Active, 0, -1).Val())
		ttl1 := e.rdb.PTTL(ctx, e.k.RvJti("j1")).Val().Milliseconds()
		require.Greater(t, ttl1, int64(290_000))
		require.LessOrEqual(t, ttl1, int64(301_000)) // admExp is host time, the Lua uses Redis TIME (small skew)
		require.Greater(t, e.rdb.PTTL(ctx, e.k.RvJti("j-pg")).Val().Milliseconds(), int64(110_000))
		require.False(t, e.rdb.SIsMember(ctx, e.k.Pre, "c1").Val())
		// no entry: still rvc, nothing else created
		require.NoError(t, s.RevokeCustomer(ctx, "c2", nil))
		require.Zero(t, e.rdb.Exists(ctx, e.k.Entry("c2")).Val())
		require.Equal(t, store.JoinOutcome{Kind: store.JoinRevoked}, e.join(t, "c2", nil))
	})

	e.run(t, "releaseActive (order.paid ends the admission): rv:{jti}, out of active, USED_UP; only the matching jti", func(t *testing.T) {
		now := time.Now().UnixMilli()
		e.putEntry(t, "c1", store.Entry{Seq: i64(3), Status: core.EntryAdmitted, Jti: str("j1"), AdmExp: i64(now + 300_000), AdmJwt: str("x")})
		require.NoError(t, e.rdb.ZAdd(ctx, e.k.Active, zm(now+300_000, "j1"), zm(now+300_000, "j2")).Err())
		// an older paid jti of c1 (the entry moved on to j1): its token dies (rv for the PG ttl), j1 is untouched
		ok, err := s.ReleaseActive(ctx, "c1", "j0", 120_000, true)
		require.NoError(t, err)
		require.False(t, ok)
		require.Greater(t, e.rdb.PTTL(ctx, e.k.RvJti("j0")).Val().Milliseconds(), int64(110_000))
		require.Zero(t, e.rdb.Exists(ctx, e.k.RvJti("j1")).Val())
		require.Equal(t, []string{"j1", "j2"}, e.rdb.ZRange(ctx, e.k.Active, 0, -1).Val())
		require.Equal(t, core.EntryAdmitted, e.getEntry(t, "c1").Status)

		ok, err = s.ReleaseActive(ctx, "c1", "j1", 0, true)
		require.NoError(t, err)
		require.True(t, ok)
		require.Equal(t, []string{"j2"}, e.rdb.ZRange(ctx, e.k.Active, 0, -1).Val())
		en := e.getEntry(t, "c1")
		require.Equal(t, core.EntryUsedUp, en.Status)
		require.Equal(t, "j1", *en.Jti)
		ttl := e.rdb.PTTL(ctx, e.k.RvJti("j1")).Val().Milliseconds()
		require.Greater(t, ttl, int64(290_000)) // the entry's admExp wins over the caller's ttl
		require.LessOrEqual(t, ttl, int64(301_000))
		require.Zero(t, e.rdb.Exists(ctx, e.k.RvCid("c1")).Val(), "a jti revocation, never the customer")
		// idempotent: a redelivery changes nothing
		ok, err = s.ReleaseActive(ctx, "c1", "j1", 0, true)
		require.NoError(t, err)
		require.True(t, ok)
		require.Equal(t, core.EntryUsedUp, e.getEntry(t, "c1").Status)

		// rejoin after paying: a new number at the back
		e.setIssued(t, 5)
		r := e.join(t, "c1", i64(3))
		require.Equal(t, store.JoinNew, r.Kind)
		require.Greater(t, seqOf(t, r), int64(3))
	})

	e.run(t, "releaseActive without end (no-jti order.paid): the slot only, the admission lives on", func(t *testing.T) {
		now := time.Now().UnixMilli()
		e.putEntry(t, "c1", store.Entry{Seq: i64(3), Status: core.EntryAdmitted, Jti: str("j1"), AdmExp: i64(now + 300_000), AdmJwt: str("x")})
		require.NoError(t, e.rdb.ZAdd(ctx, e.k.Active, zm(now+300_000, "j1")).Err())
		ok, err := s.ReleaseActive(ctx, "c1", "j0", 120_000, false)
		require.NoError(t, err)
		require.False(t, ok)
		require.Zero(t, e.rdb.Exists(ctx, e.k.RvJti("j0")).Val())
		ok, err = s.ReleaseActive(ctx, "c1", "j1", 120_000, false)
		require.NoError(t, err)
		require.True(t, ok)
		require.Empty(t, e.rdb.ZRange(ctx, e.k.Active, 0, -1).Val())
		require.Zero(t, e.rdb.Exists(ctx, e.k.RvJti("j1")).Val())
		require.Equal(t, core.EntryAdmitted, e.getEntry(t, "c1").Status)
	})

	e.run(t, "releaseActive keeps a REVOKED entry REVOKED", func(t *testing.T) {
		now := time.Now().UnixMilli()
		e.putEntry(t, "c1", store.Entry{Seq: i64(3), Status: core.EntryRevoked, Jti: str("j1"), AdmExp: i64(now + 300_000), AdmJwt: str("x")})
		ok, err := s.ReleaseActive(ctx, "c1", "j1", 0, true)
		require.NoError(t, err)
		require.True(t, ok)
		require.Equal(t, core.EntryRevoked, e.getEntry(t, "c1").Status)
	})

	e.run(t, "W4c: expired user rejoins and can redeem new ticket (firstTryAt cleared)", func(t *testing.T) {
		a := e.join(t, "c1", nil)
		require.EqualValues(t, 1, seqOf(t, a))
		e.setServing(t, 1)
		e.addPassed(t, 0, 1)
		// never tried; 800 s of active time since being called > redeemWindow 600 s
		e.setActiveClock(t, 800_000)
		r := e.redeem(t, "c1", 1, "j1")
		require.Equal(t, store.RedeemError, r.Kind)
		require.Equal(t, core.ErrTicketExpired, r.Code)
		require.Equal(t, core.EntryExpired, e.getEntry(t, "c1").Status)

		b := e.join(t, "c1", i64(1))
		require.Equal(t, store.JoinNew, b.Kind)
		require.EqualValues(t, 2, seqOf(t, b))
		require.Equal(t, store.Entry{Seq: i64(2), Status: core.EntryWaiting}, unstamped(*b.Entry))

		e.setServing(t, 2)
		e.addPassed(t, 800_000, 2)
		r = e.redeem(t, "c1", 2, "j2")
		require.Equal(t, store.RedeemReserved, r.Kind)
		require.Equal(t, "j2", r.Jti)
	})

	e.run(t, "join in PREQUEUE gives PRE with seq null, SADD pre", func(t *testing.T) {
		e.setCfg(t, 1_000_000, func(c *store.WrCfg) { c.State = core.StatePrequeue })
		r := e.join(t, "c1", nil)
		require.Equal(t, store.JoinNew, r.Kind)
		require.Equal(t, store.Entry{Status: core.EntryPre}, unstamped(*r.Entry))
		require.True(t, e.rdb.SIsMember(ctx, e.k.Pre, "c1").Val())
		require.Zero(t, e.rdb.Exists(ctx, e.k.Issued).Val())
		// reload while still in the pre-queue returns the same record
		again := e.join(t, "c1", nil)
		require.Equal(t, store.JoinExisting, again.Kind)
		require.Equal(t, store.Entry{Status: core.EntryPre}, unstamped(*again.Entry))
	})

	e.run(t, "join when e missing and ticketSeq given is NEED_PG_RESTORE", func(t *testing.T) {
		require.Equal(t, store.JoinOutcome{Kind: store.JoinNeedPGRestore}, e.join(t, "c1", i64(5)))
		require.Zero(t, e.rdb.Exists(ctx, e.k.Entry("c1")).Val())
		require.NoError(t, s.RestoreEntry(ctx, "c1", store.Entry{Seq: i64(5), Status: core.EntryWaiting}))
		r := e.join(t, "c1", i64(5))
		require.Equal(t, store.JoinExisting, r.Kind)
		require.Equal(t, store.Entry{Seq: i64(5), Status: core.EntryWaiting}, unstamped(*r.Entry))
		require.Greater(t, e.rdb.TTL(ctx, e.k.Entry("c1")).Val(), 86_000*time.Second)
	})

	e.run(t, "restoreEntry never clobbers a record created meanwhile; restored PRE rejoins the pre set", func(t *testing.T) {
		fresh := e.join(t, "c1", nil)
		require.NoError(t, s.RestoreEntry(ctx, "c1", store.Entry{Seq: i64(99), Status: core.EntryWaiting}))
		require.Equal(t, fresh.Entry, e.getEntry(t, "c1"))

		e.patchCfg(t, "state", "PREQUEUE")
		require.NoError(t, s.RestoreEntry(ctx, "p1", store.Entry{Status: core.EntryPre}))
		require.True(t, e.rdb.SIsMember(ctx, e.k.Pre, "p1").Val())
	})

	e.run(t, "join returns CEILING_REACHED when issued >= ceiling", func(t *testing.T) {
		e.setCfg(t, 2)
		require.EqualValues(t, 1, seqOf(t, e.join(t, "a", nil)))
		require.EqualValues(t, 2, seqOf(t, e.join(t, "b", nil)))
		require.Equal(t, store.JoinOutcome{Kind: store.JoinCeilingReached}, e.join(t, "c", nil))
		require.Equal(t, "2", e.rdb.Get(ctx, e.k.Issued).Val())
		require.Zero(t, e.rdb.Exists(ctx, e.k.Entry("c")).Val())
		// missing ceiling fails closed
		require.NoError(t, e.rdb.Del(ctx, e.k.Ceiling).Err())
		require.Equal(t, store.JoinOutcome{Kind: store.JoinCeilingReached}, e.join(t, "d", nil))
	})

	e.run(t, "existing PRE/WAITING entry is returned unchanged (branch 3)", func(t *testing.T) {
		a := e.join(t, "c1", nil)
		b := e.join(t, "c1", i64(999))
		require.Equal(t, store.JoinOutcome{Kind: store.JoinExisting, Entry: a.Entry}, b)
	})

	e.run(t, "ADMITTED with live admission returns it (branch 2); expired admission gives new seq", func(t *testing.T) {
		exp := time.Now().UnixMilli() + 600_000
		e.putEntry(t, "c1", store.Entry{Seq: i64(3), Status: core.EntryAdmitted, Jti: str("j"), AdmExp: i64(exp), AdmJwt: str("jwt")})
		require.Equal(t, store.JoinOutcome{Kind: store.JoinAdmitted, Entry: &store.Entry{
			Seq: i64(3), Status: core.EntryAdmitted, Jti: str("j"), AdmExp: i64(exp), AdmJwt: str("jwt"),
		}}, e.join(t, "c1", i64(3)))
		e.putEntry(t, "c2", store.Entry{Seq: i64(4), Status: core.EntryAdmitted, Jti: str("k"), AdmExp: i64(time.Now().UnixMilli() - 60_000), AdmJwt: str("jwt")})
		r := e.join(t, "c2", i64(4))
		require.Equal(t, store.JoinNew, r.Kind)
		require.EqualValues(t, 1, seqOf(t, r))
		require.Equal(t, core.EntryWaiting, r.Entry.Status)
		require.Nil(t, r.Entry.Jti)
	})

	e.run(t, "USED_UP / ABANDONED / EXPIRED rejoin get a new seq at the end", func(t *testing.T) {
		e.setIssued(t, 10)
		for _, c := range []struct {
			cid    string
			status core.EntryStatus
		}{{"u", core.EntryUsedUp}, {"a", core.EntryAbandoned}, {"x", core.EntryExpired}} {
			e.putEntry(t, c.cid, store.Entry{Seq: i64(1), Status: c.status, FirstTryAt: i64(5), HoldsUsed: 3})
		}
		var seqs []int64
		for _, cid := range []string{"u", "a", "x"} {
			r := e.join(t, cid, i64(1))
			require.Equal(t, store.JoinNew, r.Kind)
			require.Equal(t, core.EntryWaiting, r.Entry.Status)
			require.Nil(t, r.Entry.FirstTryAt)
			require.Zero(t, r.Entry.HoldsUsed)
			seqs = append(seqs, seqOf(t, r))
		}
		require.Equal(t, []int64{11, 12, 13}, seqs)
	})

	e.run(t, "state outcomes: OFF, DRAINING, RECOVERING, and missing cfg is RECOVERING", func(t *testing.T) {
		for _, st := range []core.WrState{core.StateOff, core.StateDraining, core.StateRecovering} {
			e.patchCfg(t, "state", string(st))
			require.Equal(t, store.JoinOutcome{Kind: store.JoinState, State: st}, e.join(t, "c1", nil))
		}
		require.NoError(t, e.rdb.Del(ctx, e.k.Cfg).Err())
		require.Equal(t, store.JoinOutcome{Kind: store.JoinState, State: core.StateRecovering}, e.join(t, "c1", nil))
		cfg, err := s.ReadCfg(ctx)
		require.NoError(t, err)
		require.Nil(t, cfg)
		require.Zero(t, e.rdb.Exists(ctx, e.k.Entry("c1")).Val())
	})

	e.run(t, "OPENING and PAUSED issue seqs; PREQUEUE does not", func(t *testing.T) {
		e.patchCfg(t, "state", "OPENING")
		require.EqualValues(t, 1, seqOf(t, e.join(t, "a", nil)))
		e.patchCfg(t, "state", "PAUSED", "hardPause", "1")
		require.EqualValues(t, 2, seqOf(t, e.join(t, "b", nil)))
	})
}

func TestLeave(t *testing.T) {
	e := startEnv(t)
	s := e.s

	e.run(t, "WAITING becomes ABANDONED, keeps seq, counts abandons; seq is never handed back", func(t *testing.T) {
		a := e.join(t, "c1", nil)
		sec := e.redisSec(t)
		_, err := s.Leave(ctx, "c1")
		require.NoError(t, err)
		en := e.getEntry(t, "c1")
		require.Equal(t, core.EntryAbandoned, en.Status)
		require.EqualValues(t, seqOf(t, a), *en.Seq)
		w, err := s.StatsWindow(ctx, sec-2, sec+2)
		require.NoError(t, err)
		require.EqualValues(t, 1, w["abandons"])
		r := e.redeem(t, "c1", seqOf(t, a), "j")
		require.Equal(t, core.ErrTicketExpired, r.Code)
		b := e.join(t, "c1", i64(seqOf(t, a)))
		require.Equal(t, store.JoinNew, b.Kind)
		require.Greater(t, seqOf(t, b), seqOf(t, a))
	})

	e.run(t, "PRE becomes ABANDONED and SREM pre", func(t *testing.T) {
		e.patchCfg(t, "state", "PREQUEUE")
		e.join(t, "c1", nil)
		e.join(t, "c2", nil)
		_, err := s.Leave(ctx, "c1")
		require.NoError(t, err)
		require.Equal(t, []string{"c2"}, e.rdb.SMembers(ctx, e.k.Pre).Val())
		en := e.getEntry(t, "c1")
		require.Nil(t, en.Seq)
		require.Equal(t, core.EntryAbandoned, en.Status)
		// rejoin during the pre-queue goes back into the pre set
		r := e.join(t, "c1", nil)
		require.Equal(t, store.JoinNew, r.Kind)
		require.Equal(t, core.EntryPre, r.Entry.Status)
		require.True(t, e.rdb.SIsMember(ctx, e.k.Pre, "c1").Val())
	})

	e.run(t, "is a no-op for missing, REVOKED, ADMITTED and already-final entries", func(t *testing.T) {
		left, err := s.Leave(ctx, "ghost")
		require.NoError(t, err)
		require.False(t, left)
		require.Zero(t, e.rdb.Exists(ctx, e.k.Entry("ghost")).Val())
		exp := time.Now().UnixMilli() + 60_000
		e.putEntry(t, "r", store.Entry{Seq: i64(1), Status: core.EntryRevoked})
		e.putEntry(t, "a", store.Entry{Seq: i64(2), Status: core.EntryAdmitted, Jti: str("j"), AdmExp: i64(exp), AdmJwt: str("jwt")})
		e.putEntry(t, "x", store.Entry{Seq: i64(3), Status: core.EntryExpired})
		for _, cid := range []string{"r", "a", "x"} {
			_, err := s.Leave(ctx, cid)
			require.NoError(t, err)
		}
		require.Equal(t, core.EntryRevoked, e.getEntry(t, "r").Status)
		require.Equal(t, core.EntryAdmitted, e.getEntry(t, "a").Status)
		require.Equal(t, core.EntryExpired, e.getEntry(t, "x").Status)
		sec := e.redisSec(t)
		w, err := s.StatsWindow(ctx, sec-2, sec+2)
		require.NoError(t, err)
		require.Zero(t, w["abandons"])
	})
}
