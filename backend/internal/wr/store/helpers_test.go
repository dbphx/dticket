//go:build int

package store_test

import (
	"context"
	"fmt"
	"testing"
	"time"

	"github.com/redis/go-redis/v9"
	"github.com/stretchr/testify/require"

	"github.com/dticket/backend/internal/platform"
	"github.com/dticket/backend/internal/testkit"
	"github.com/dticket/backend/internal/wr/core"
	"github.com/dticket/backend/internal/wr/store"
)

// Test-only helpers (apps/queue/test/redis/helpers.ts): write Redis state directly through core.Keys so
// tests can set up cfg, serving, passed, ceiling and entries without going through the controller.

var ctx = context.Background()

func i64(v int64) *int64   { return &v }
func str(v string) *string { return &v }

func defaultCfg(mods ...func(*store.WrCfg)) store.WrCfg {
	c := store.WrCfg{
		State: core.StateActive, SessionID: "s1", Epoch: 7, Gen: 1, Version: 1,
		Rate: 70, Burst: 140, MaxActive: 21000, HoldRate: 150, HoldBudget: 6,
		AdmissionTtlS: 900, RedeemWindowS: 600, BrakeFactor: 1, HardPause: false, AutoBrake: true,
		RequirePhoneVerified: true, TurnstileMode: "managed",
		OpensAt: 1_763_640_000_000, PrequeueAt: 1_763_639_100_000,
	}
	for _, m := range mods {
		m(&c)
	}
	return c
}

type env struct {
	rdb *redis.Client
	s   *store.Store
	k   core.Keys
	// before runs after the default reset in every run().
	before func(t *testing.T)
}

// startEnv starts one Redis container shared by the subtests of a group.
func startEnv(t *testing.T) *env {
	t.Helper()
	rdb, err := platform.NewRedis(testkit.StartRedis(t), platform.RedisTuning{})
	require.NoError(t, err)
	t.Cleanup(func() { _ = rdb.Close() })
	return &env{rdb: rdb, s: store.New(rdb, "main"), k: core.NewKeys("main")}
}

// run is one TS `it`: flushdb + ACTIVE cfg (the TS beforeEach), then the optional group hook.
func (e *env) run(t *testing.T, name string, fn func(t *testing.T)) {
	t.Run(name, func(t *testing.T) {
		require.NoError(t, e.rdb.FlushDB(ctx).Err())
		e.setCfg(t, 1_000_000)
		if e.before != nil {
			e.before(t)
		}
		fn(t)
	})
}

// setCfg writes the full default cfg (+ overrides) and the ceiling.
func (e *env) setCfg(t *testing.T, ceiling int64, mods ...func(*store.WrCfg)) {
	t.Helper()
	require.NoError(t, e.rdb.Del(ctx, e.k.Cfg).Err())
	require.NoError(t, e.rdb.HSet(ctx, e.k.Cfg, store.CfgToHash(defaultCfg(mods...))).Err())
	require.NoError(t, e.rdb.Set(ctx, e.k.Ceiling, ceiling, 0).Err())
}

// patchCfg HSETs raw cfg fields: pairs of field, value.
func (e *env) patchCfg(t *testing.T, kv ...any) {
	t.Helper()
	require.NoError(t, e.rdb.HSet(ctx, e.k.Cfg, kv...).Err())
}

func (e *env) setNum(t *testing.T, key string, n int64) {
	t.Helper()
	require.NoError(t, e.rdb.Set(ctx, key, n, 0).Err())
}
func (e *env) setServing(t *testing.T, n int64)     { e.setNum(t, e.k.Serving, n) }
func (e *env) setIssued(t *testing.T, n int64)      { e.setNum(t, e.k.Issued, n) }
func (e *env) setActiveClock(t *testing.T, n int64) { e.setNum(t, e.k.ActiveClock, n) }

// addPassed records that N reached serving at activeClockMs (same member format as advance.lua).
func (e *env) addPassed(t *testing.T, activeClockMs, serving int64) {
	t.Helper()
	require.NoError(t, e.rdb.ZAdd(ctx, e.k.Passed, redis.Z{Score: float64(serving), Member: pad16(activeClockMs)}).Err())
}

func (e *env) revokeCid(t *testing.T, cid string) {
	t.Helper()
	require.NoError(t, e.rdb.Set(ctx, e.k.RvCid(cid), "1", time.Hour).Err())
}

// putEntry writes an e:{cid} hash; an empty Status defaults to WAITING.
func (e *env) putEntry(t *testing.T, cid string, en store.Entry) {
	t.Helper()
	if en.Status == "" {
		en.Status = core.EntryWaiting
	}
	require.NoError(t, e.rdb.Del(ctx, e.k.Entry(cid)).Err())
	require.NoError(t, e.rdb.HSet(ctx, e.k.Entry(cid), store.EntryToHash(en)).Err())
	require.NoError(t, e.rdb.Expire(ctx, e.k.Entry(cid), 86_400*time.Second).Err())
}

func (e *env) redisSec(t *testing.T) int64 {
	t.Helper()
	tm, err := e.rdb.Time(ctx).Result()
	require.NoError(t, err)
	return tm.Unix()
}

func (e *env) redisNowMs(t *testing.T) int64 {
	t.Helper()
	tm, err := e.rdb.Time(ctx).Result()
	require.NoError(t, err)
	return tm.UnixMilli()
}

// unstamped drops UpdatedAt (Redis TIME of the last write) for whole-entry comparisons.
func unstamped(e store.Entry) store.Entry {
	e.UpdatedAt = 0
	return e
}

func (e *env) getEntry(t *testing.T, cid string) *store.Entry {
	t.Helper()
	en, err := e.s.GetEntry(ctx, cid)
	require.NoError(t, err)
	return en
}

func (e *env) join(t *testing.T, cid string, ticketSeq *int64) store.JoinOutcome {
	t.Helper()
	r, err := e.s.Join(ctx, cid, ticketSeq)
	require.NoError(t, err)
	return r
}

func (e *env) redeem(t *testing.T, cid string, seq int64, jti string) store.RedeemOutcome {
	t.Helper()
	r, err := e.s.Redeem(ctx, cid, seq, jti)
	require.NoError(t, err)
	return r
}

func (e *env) advance(t *testing.T, leader string, step, dtMs int64, counting bool) (int64, int64) {
	t.Helper()
	s, c, err := e.s.Advance(ctx, leader, step, dtMs, counting, false)
	require.NoError(t, err)
	return s, c
}

func (e *env) leader(t *testing.T, id string, ttl time.Duration) {
	t.Helper()
	ok, err := e.s.AcquireLeader(ctx, id, ttl)
	require.NoError(t, err)
	require.True(t, ok)
}

func seqOf(t *testing.T, r store.JoinOutcome) int64 {
	t.Helper()
	require.NotNil(t, r.Entry, "no entry in %+v", r)
	require.NotNil(t, r.Entry.Seq, "no seq in %+v", r.Entry)
	return *r.Entry.Seq
}

func pad16(n int64) string { return fmt.Sprintf("%016d", n) }

func zm(score int64, member string) redis.Z { return redis.Z{Score: float64(score), Member: member} }
