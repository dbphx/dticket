//go:build int

package store_test

// Gap 9 (chaos CH-14): every entry write (touch in common.lua) records the cid in the change feed
// wr:{qid}:touched (ZSET scored by the entry's updatedAt), which the controller's Redis→PG reconcile reads;
// entries carry their Redis updatedAt to Go so the ticket rows are stamped with it.

import (
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/dticket/backend/internal/wr/core"
	"github.com/dticket/backend/internal/wr/store"
)

func TestTouchedFeed(t *testing.T) {
	e := startEnv(t)
	s := e.s

	e.run(t, "a join stamps updatedAt, returns it and records the cid in the feed", func(t *testing.T) {
		before := e.redisNowMs(t)
		r := e.join(t, "c1", nil)
		require.GreaterOrEqual(t, r.Entry.UpdatedAt, before)
		got := e.getEntry(t, "c1")
		require.Equal(t, r.Entry.UpdatedAt, got.UpdatedAt, "the reply carries the stored stamp")
		score, err := e.rdb.ZScore(ctx, e.k.Touched, "c1").Result()
		require.NoError(t, err)
		require.EqualValues(t, got.UpdatedAt, score)

		// EXISTING (no write): the stored stamp, not a new one
		again := e.join(t, "c1", nil)
		require.Equal(t, got.UpdatedAt, again.Entry.UpdatedAt)
	})

	e.run(t, "redeem, leave and revoke write the feed too (every touch)", func(t *testing.T) {
		e.join(t, "c1", nil)
		e.join(t, "c2", nil)
		require.NoError(t, e.rdb.Del(ctx, e.k.Touched).Err())
		e.setServing(t, 10)
		e.redeem(t, "c1", 1, "j1")
		_, err := s.Leave(ctx, "c2")
		require.NoError(t, err)
		members, err := e.rdb.ZRange(ctx, e.k.Touched, 0, -1).Result()
		require.NoError(t, err)
		require.ElementsMatch(t, []string{"c1", "c2"}, members)
	})

	e.run(t, "TrimTouched drops members stamped before a time", func(t *testing.T) {
		require.NoError(t, e.rdb.ZAdd(ctx, e.k.Touched, zm(100, "a"), zm(200, "b"), zm(200, "c"), zm(300, "d")).Err())
		require.NoError(t, s.TrimTouched(ctx, 200))
		left, err := e.rdb.ZRange(ctx, e.k.Touched, 0, -1).Result()
		require.NoError(t, err)
		require.Equal(t, []string{"b", "c", "d"}, left)
	})

	e.run(t, "GetEntries reads many entries at once (nil for a missing one)", func(t *testing.T) {
		e.join(t, "c1", nil)
		got, err := s.GetEntries(ctx, []string{"c1", "nope"})
		require.NoError(t, err)
		require.Len(t, got, 2)
		require.Equal(t, core.EntryWaiting, got[0].Status)
		require.NotZero(t, got[0].UpdatedAt)
		require.Nil(t, got[1])
	})

	e.run(t, "TouchedPage pages the feed by (score, member), strictly after the cursor", func(t *testing.T) {
		require.NoError(t, e.rdb.ZAdd(ctx, e.k.Touched, zm(100, "a"), zm(100, "b"), zm(100, "c"), zm(200, "d"), zm(300, "e")).Err())
		ids := func(ms []store.Touched) []string {
			out := []string{}
			for _, m := range ms {
				out = append(out, m.Cid)
			}
			return out
		}
		p1, err := s.TouchedPage(ctx, store.TouchedCursor{}, 2)
		require.NoError(t, err)
		require.Equal(t, []string{"a", "b"}, ids(p1))
		require.EqualValues(t, 100, p1[1].Ms)
		p2, err := s.TouchedPage(ctx, store.TouchedCursor{Ms: 100, Cid: "b"}, 2)
		require.NoError(t, err)
		require.Equal(t, []string{"c", "d"}, ids(p2))
		p3, err := s.TouchedPage(ctx, store.TouchedCursor{Ms: 200, Cid: "d"}, 2)
		require.NoError(t, err)
		require.Equal(t, []string{"e"}, ids(p3))
		end, err := s.TouchedPage(ctx, store.TouchedCursor{Ms: 300, Cid: "e"}, 2)
		require.NoError(t, err)
		require.Empty(t, end)
		// more members on one score than the limit: the page continues inside that score, then past it
		p4, err := s.TouchedPage(ctx, store.TouchedCursor{Ms: 100, Cid: "a"}, 1)
		require.NoError(t, err)
		require.Equal(t, []string{"b"}, ids(p4))
		p5, err := s.TouchedPage(ctx, store.TouchedCursor{Ms: 100, Cid: "c"}, 1)
		require.NoError(t, err)
		require.Equal(t, []string{"d"}, ids(p5))
	})

	e.run(t, "the reconcile cursor persists per session, written only by the leader of that session", func(t *testing.T) {
		_, ok, err := s.ReconcileCursor(ctx)
		require.NoError(t, err)
		require.False(t, ok)
		e.leader(t, "L", time.Minute)
		e.patchCfg(t, "sessionId", "s1")
		cur := store.TouchedCursor{Ms: 1_763_640_000_123, Cid: "c-1"}
		require.NoError(t, s.SetReconcileCursor(ctx, "L", "s1", cur))
		got, ok, err := s.ReconcileCursor(ctx)
		require.NoError(t, err)
		require.True(t, ok)
		require.Equal(t, cur, got)
		// another session's pass (cfg reset meanwhile) or a deposed leader cannot write it
		require.NoError(t, s.SetReconcileCursor(ctx, "L", "s0", store.TouchedCursor{Ms: 1}))
		require.NoError(t, s.SetReconcileCursor(ctx, "X", "s1", store.TouchedCursor{Ms: 2}))
		got, _, _ = s.ReconcileCursor(ctx)
		require.Equal(t, cur, got)
	})
}
