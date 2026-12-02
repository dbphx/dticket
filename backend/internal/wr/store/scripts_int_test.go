//go:build int

package store_test

import (
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/dticket/backend/internal/wr/core"
	"github.com/dticket/backend/internal/wr/store"
)

// Review focus 5: a Redis restart/failover drops the script cache; every Lua call must survive NOSCRIPT.
func TestScriptsSurviveScriptFlush(t *testing.T) {
	e := startEnv(t)
	e.run(t, "join, pipelined releaseActiveMany and leader scripts after SCRIPT FLUSH", func(t *testing.T) {
		r1, err := e.s.Join(ctx, "c1", nil)
		require.NoError(t, err)
		require.Equal(t, store.JoinNew, r1.Kind)

		require.NoError(t, e.rdb.ScriptFlush(ctx).Err())
		r2, err := e.s.Join(ctx, "c2", nil)
		require.NoError(t, err)
		require.Equal(t, store.JoinNew, r2.Kind)
		require.EqualValues(t, 2, seqOf(t, r2))

		// the pipelined path has no built-in fallback: it must retry the NOSCRIPT replies itself
		now := time.Now().UnixMilli()
		e.putEntry(t, "a", store.Entry{Seq: i64(1), Status: core.EntryAdmitted, Jti: str("ja"), AdmExp: i64(now + 60_000), AdmJwt: str("x")})
		e.putEntry(t, "b", store.Entry{Seq: i64(2), Status: core.EntryAdmitted, Jti: str("jb"), AdmExp: i64(now + 60_000), AdmJwt: str("x")})
		require.NoError(t, e.rdb.ZAdd(ctx, e.k.Active, zm(now+60_000, "ja"), zm(now+60_000, "jb")).Err())
		require.NoError(t, e.rdb.ScriptFlush(ctx).Err())
		n, err := e.s.ReleaseActiveMany(ctx, []store.CustomerJti{{CustomerID: "a", Jti: "ja", End: true}, {CustomerID: "b", Jti: "jb"}, {CustomerID: "b", Jti: "nope"}})
		require.NoError(t, err)
		require.EqualValues(t, 2, n)

		e.leader(t, "L", 5*time.Second)
		require.NoError(t, e.rdb.ScriptFlush(ctx).Err())
		ok, err := e.s.RenewLeader(ctx, "L", 5_000)
		require.NoError(t, err)
		require.True(t, ok)
	})
}

// Review focus 3: TTL units. e:{cid} is 24 h in seconds; the Lua sets it in whole seconds.
func TestTTLUnits(t *testing.T) {
	e := startEnv(t)
	e.run(t, "entry key PTTL is within (86_399_000, 86_400_000] ms after join", func(t *testing.T) {
		_, err := e.s.Join(ctx, "c1", nil)
		require.NoError(t, err)
		pttl := e.rdb.PTTL(ctx, e.k.Entry("c1")).Val().Milliseconds()
		require.Greater(t, pttl, int64(86_399_000))
		require.LessOrEqual(t, pttl, int64(86_400_000))
		require.EqualValues(t, store.EntryTTLS*1000, 86_400_000)
	})
}
