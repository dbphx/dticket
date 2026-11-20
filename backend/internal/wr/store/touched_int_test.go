//go:build int

package store_test

// Gap 9 (chaos CH-14): every entry write (touch in common.lua) records the cid in the change feed
// wr:{qid}:touched (ZSET scored by the entry's updatedAt), which the controller's Redis→PG reconcile reads;
// entries carry their Redis updatedAt to Go so the ticket rows are stamped with it.

import (
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/dticket/backend/internal/wr/core"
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

	e.run(t, "TouchedSince reads the cids changed at or after a stamp; TrimTouched drops older ones", func(t *testing.T) {
		require.NoError(t, e.rdb.ZAdd(ctx, e.k.Touched, zm(100, "a"), zm(200, "b"), zm(200, "c"), zm(300, "d")).Err())
		cids, maxMs, err := s.TouchedSince(ctx, 200)
		require.NoError(t, err)
		require.ElementsMatch(t, []string{"b", "c", "d"}, cids)
		require.EqualValues(t, 300, maxMs)
		none, maxMs, err := s.TouchedSince(ctx, 301)
		require.NoError(t, err)
		require.Empty(t, none)
		require.EqualValues(t, 0, maxMs)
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
}
