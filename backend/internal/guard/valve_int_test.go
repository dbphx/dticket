//go:build int

package guard

// §7.9 steps 5–6 (W14): valve 2 per admission (hold_budget.lua) and global (bucket2), plus the in-process
// fallbacks when Redis is down (port of test/valve.int.test.ts), and the B1 fix: a timeout never counts
// as "Redis down".

import (
	"context"
	"fmt"
	"strconv"
	"sync"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/redis/go-redis/v9"
	"github.com/stretchr/testify/require"

	"github.com/dticket/backend/internal/testkit"
	"github.com/dticket/backend/internal/wr/core"
)

type valveOpts struct {
	rdb          redis.UniversalClient
	clock        *fakeClock
	apiTaskCount int
	limits       *HoldLimits
	timeout      time.Duration
}

func (e *env) valveOf(o valveOpts) *HoldValve {
	rdb := o.rdb
	if rdb == nil {
		rdb = e.rdb
	}
	var now func() time.Time
	if o.clock != nil {
		now = o.clock.Now
	}
	n := o.apiTaskCount
	if n == 0 {
		n = 1
	}
	lim := HoldLimits{HoldBudget: 6, HoldRate: 150}
	if o.limits != nil {
		lim = *o.limits
	}
	to := o.timeout
	if to == 0 {
		to = 300 * time.Millisecond
	}
	return NewHoldValve(HoldValveOptions{Redis: rdb, Now: now, TaskCount: func() int { return n }, RedisTimeout: to,
		Limits: func() HoldLimits { return lim }})
}

func codeOf(err error) string {
	if err == nil {
		return "OK"
	}
	if we, ok := err.(*core.WrError); ok {
		return string(we.Code)
	}
	return err.Error()
}

func count(xs []string, v string) int {
	n := 0
	for _, x := range xs {
		if x == v {
			n++
		}
	}
	return n
}

func TestValve(t *testing.T) {
	e := startEnv(t)
	run := func(name string, f func(t *testing.T)) {
		t.Run(name, func(t *testing.T) { e.reset(t); f(t) })
	}
	none := HoldCheckOpts{}

	// ---------- W14: per admission ----------
	run("one admission, 20 calls in 10 s → ≤ holdBudget successes spaced ≥ 3 s; others HOLD_BUDGET_EXCEEDED", func(t *testing.T) {
		sid := e.seedLive(t, liveOpts{})
		a := e.admit(t, admitOpts{sessionID: sid})
		g := New(Deps{Redis: e.rdb, Pool: e.pool, Directory: e.dirOf(e.pool), JwksURL: e.issuer.jwksURL})
		var okAt []time.Time
		rejected := 0
		for i := 0; i < 20; i++ {
			err := g.Check(bg, req(a.token, "header"), a.cid)
			if err == nil {
				okAt = append(okAt, time.Now())
			} else {
				we := rejects(t, err, core.ErrHoldBudgetExceeded)
				ms, ok := number(we.Details["retryAfterMs"])
				require.True(t, ok)
				require.Greater(t, ms, 0.0)
				rejected++
			}
			time.Sleep(500 * time.Millisecond)
		}
		require.GreaterOrEqual(t, len(okAt), 3)
		require.LessOrEqual(t, len(okAt), 6)
		require.Equal(t, 20, len(okAt)+rejected)
		for i := 1; i < len(okAt); i++ {
			require.GreaterOrEqual(t, okAt[i].Sub(okAt[i-1]), 2_950*time.Millisecond)
		}
		require.Equal(t, strconv.Itoa(len(okAt)), e.entry(t, a.cid)["holdsUsed"])
		require.Equal(t, len(okAt), e.statsSum(t, "holds"))
		require.Equal(t, rejected, e.statsSum(t, "hold429"))
	})
	run("holdsUsed >= holdBudget → HOLD_BUDGET_EXCEEDED; holdBudget comes from the caller (ARGV)", func(t *testing.T) {
		sid := e.seedLive(t, liveOpts{holdBudget: intp(6)})
		a := e.admit(t, admitOpts{sessionID: sid, holdsUsed: 2})
		v := e.valveOf(valveOpts{limits: &HoldLimits{HoldBudget: 3, HoldRate: 150}})
		require.NoError(t, v.Check(bg, a.cid, a.jti, none))
		en := e.entry(t, a.cid)
		require.Equal(t, "3", en["holdsUsed"])
		require.Equal(t, a.jti, en["lastHoldJti"])
		require.NoError(t, e.rdb.HDel(bg, k.Entry(a.cid), "lastHoldAt").Err()) // spacing out of the way
		we := rejects(t, v.Check(bg, a.cid, a.jti, none), core.ErrHoldBudgetExceeded)
		require.Equal(t, map[string]any{"retryAfterMs": nil}, we.Details)
		require.Equal(t, "3", e.entry(t, a.cid)["holdsUsed"])
	})
	run("holdBudget defaults to 6 when no limits are given", func(t *testing.T) {
		sid := e.seedLive(t, liveOpts{holdBudget: intp(1)})
		a := e.admit(t, admitOpts{sessionID: sid, holdsUsed: 5})
		v := NewHoldValve(HoldValveOptions{Redis: e.rdb, RedisTimeout: 300 * time.Millisecond})
		require.NoError(t, v.Check(bg, a.cid, a.jti, none))
		require.NoError(t, e.rdb.HDel(bg, k.Entry(a.cid), "lastHoldAt").Err())
		rejects(t, v.Check(bg, a.cid, a.jti, none), core.ErrHoldBudgetExceeded)
	})
	run("entry with an empty jti (restore_entries before restore_admissions) → in-process budget, not INVALID", func(t *testing.T) {
		sid := e.seedLive(t, liveOpts{})
		a := e.admit(t, admitOpts{sessionID: sid, entry: map[string]string{"jti": ""}})
		v := e.valveOf(valveOpts{})
		require.NoError(t, v.Check(bg, a.cid, a.jti, none))
		require.Equal(t, "0", e.entry(t, a.cid)["holdsUsed"])                   // the half-restored entry is left alone
		rejects(t, v.Check(bg, a.cid, a.jti, none), core.ErrHoldBudgetExceeded) // in-process 3 s spacing
		require.Equal(t, 1, e.statsSum(t, "holds"))                             // the Redis bucket still counted it
	})
	run("non-empty jti mismatch while RECOVERING → transient INVENTORY_BUSY, outside recovery ADMISSION_INVALID", func(t *testing.T) {
		sid := e.seedLive(t, liveOpts{})
		a := e.admit(t, admitOpts{sessionID: sid})
		other := uuid.NewString()
		busy := rejects(t, e.valveOf(valveOpts{}).Check(bg, a.cid, other, HoldCheckOpts{Recovering: true}), core.ErrInventoryBusy)
		require.Equal(t, map[string]any{"retryAfterS": 1}, busy.Details)
		rejects(t, e.valveOf(valveOpts{}).Check(bg, a.cid, other, none), core.ErrAdmissionInvalid)
	})
	run("a new admission (Task 4 reset holdsUsed, left lastHoldAt) is not held back by the old jti spacing", func(t *testing.T) {
		sid := e.seedLive(t, liveOpts{})
		a := e.admit(t, admitOpts{sessionID: sid})
		v := e.valveOf(valveOpts{})
		require.NoError(t, v.Check(bg, a.cid, a.jti, none))
		// re-admission: redeem.lua writes a new jti and holdsUsed 0 but keeps lastHoldAt / lastHoldJti
		jti2 := uuid.NewString()
		require.NoError(t, e.rdb.HSet(bg, k.Entry(a.cid), "jti", jti2, "holdsUsed", "0").Err())
		require.NoError(t, v.Check(bg, a.cid, jti2, none))
		en := e.entry(t, a.cid)
		require.Equal(t, "1", en["holdsUsed"])
		require.Equal(t, jti2, en["lastHoldJti"])
		rejects(t, v.Check(bg, a.cid, jti2, none), core.ErrHoldBudgetExceeded)
	})
	run("entry jti ≠ token jti → ADMISSION_INVALID, nothing consumed", func(t *testing.T) {
		sid := e.seedLive(t, liveOpts{})
		a := e.admit(t, admitOpts{sessionID: sid})
		rejects(t, e.valveOf(valveOpts{}).Check(bg, a.cid, uuid.NewString(), none), core.ErrAdmissionInvalid)
		require.Equal(t, "0", e.entry(t, a.cid)["holdsUsed"])
		require.Equal(t, int64(0), e.rdb.Exists(bg, k.Bucket2).Val())
	})
	run("hold refreshes the entry TTL", func(t *testing.T) {
		sid := e.seedLive(t, liveOpts{})
		a := e.admit(t, admitOpts{sessionID: sid})
		require.NoError(t, e.rdb.Expire(bg, k.Entry(a.cid), 100*time.Second).Err())
		require.NoError(t, e.valveOf(valveOpts{}).Check(bg, a.cid, a.jti, none))
		require.Greater(t, e.rdb.TTL(bg, k.Entry(a.cid)).Val(), 3_600*time.Second)
	})

	// ---------- global bucket2 ----------
	run("refills at holdRate/s with capacity holdRate; empty → INVENTORY_BUSY, counted as hold503", func(t *testing.T) {
		sid := e.seedLive(t, liveOpts{})
		v := e.valveOf(valveOpts{limits: &HoldLimits{HoldBudget: 6, HoldRate: 5}})
		// all admissions first, then the 8 checks at once: slow setup between checks must not refill the bucket
		var adms []admission
		for i := 0; i < 8; i++ {
			adms = append(adms, e.admit(t, admitOpts{sessionID: sid}))
		}
		res := make([]string, len(adms))
		var wg sync.WaitGroup
		for i, a := range adms {
			wg.Add(1)
			go func() { defer wg.Done(); res[i] = codeOf(v.Check(bg, a.cid, a.jti, none)) }()
		}
		wg.Wait()
		require.Equal(t, 5, count(res, "OK"), res)
		require.Equal(t, 3, count(res, "INVENTORY_BUSY"), res)
		require.Equal(t, 3, e.statsSum(t, "hold503"))
		time.Sleep(450 * time.Millisecond) // 5/s → 2 tokens back
		later := e.admit(t, admitOpts{sessionID: sid})
		require.NoError(t, v.Check(bg, later.cid, later.jti, none))
	})
	run("a 503 does not burn the customer budget (global check runs before holdsUsed++)", func(t *testing.T) {
		sid := e.seedLive(t, liveOpts{})
		filler := e.admit(t, admitOpts{sessionID: sid})
		v := e.valveOf(valveOpts{limits: &HoldLimits{HoldBudget: 6, HoldRate: 1}})
		require.NoError(t, v.Check(bg, filler.cid, filler.jti, none)) // bucket now empty
		a := e.admit(t, admitOpts{sessionID: sid})
		rejects(t, v.Check(bg, a.cid, a.jti, none), core.ErrInventoryBusy)
		after := e.entry(t, a.cid)
		require.Equal(t, "0", after["holdsUsed"])
		_, has := after["lastHoldAt"]
		require.False(t, has)
		time.Sleep(1_050 * time.Millisecond)
		require.NoError(t, v.Check(bg, a.cid, a.jti, none)) // no 3 s spacing either: the 503 left no lastHoldAt
		require.Equal(t, "1", e.entry(t, a.cid)["holdsUsed"])
	})
	run("a 429 does not take a global token", func(t *testing.T) {
		sid := e.seedLive(t, liveOpts{})
		limits := &HoldLimits{HoldBudget: 6, HoldRate: 1}
		a := e.admit(t, admitOpts{sessionID: sid, holdsUsed: 6})
		rejects(t, e.valveOf(valveOpts{limits: limits}).Check(bg, a.cid, a.jti, none), core.ErrHoldBudgetExceeded)
		b := e.admit(t, admitOpts{sessionID: sid})
		require.NoError(t, e.valveOf(valveOpts{limits: limits}).Check(bg, b.cid, b.jti, none))
	})
	run("missing e:{sub} (Redis lost the entry) → in-process budget, still under the Redis bucket", func(t *testing.T) {
		sid := e.seedLive(t, liveOpts{})
		v := e.valveOf(valveOpts{limits: &HoldLimits{HoldBudget: 6, HoldRate: 1}})
		cid, jti := uuid.NewString(), uuid.NewString()
		require.NoError(t, v.Check(bg, cid, jti, none))
		require.Equal(t, int64(0), e.rdb.Exists(bg, k.Entry(cid)).Val())    // never creates a partial entry
		rejects(t, v.Check(bg, cid, jti, none), core.ErrHoldBudgetExceeded) // in-process 3 s spacing
		other := e.admit(t, admitOpts{sessionID: sid})
		rejects(t, v.Check(bg, other.cid, other.jti, none), core.ErrInventoryBusy) // the Redis bucket counted it
	})

	// ---------- Redis down: in-process valve ----------
	run("budget per jti: holdBudget successes, 3 s spacing, each jti its own budget", func(t *testing.T) {
		c := newFakeClock()
		v := e.valveOf(valveOpts{rdb: deadRedis(t), clock: c, limits: &HoldLimits{HoldBudget: 3, HoldRate: 1_000}})
		jti := uuid.NewString()
		require.NoError(t, v.Check(bg, "c1", jti, none))
		r := rejects(t, v.Check(bg, "c1", jti, none), core.ErrHoldBudgetExceeded)
		require.Equal(t, map[string]any{"retryAfterMs": int64(3_000)}, r.Details)
		c.AddMs(3_000)
		require.NoError(t, v.Check(bg, "c1", jti, none))
		c.AddMs(3_000)
		require.NoError(t, v.Check(bg, "c1", jti, none))
		c.AddMs(3_000)
		r = rejects(t, v.Check(bg, "c1", jti, none), core.ErrHoldBudgetExceeded)
		require.Equal(t, map[string]any{"retryAfterMs": nil}, r.Details)
		require.NoError(t, v.Check(bg, "c1", uuid.NewString(), none))
	})
	run("global: holdRate / apiTaskCount per task; a local 503 burns no budget", func(t *testing.T) {
		c := newFakeClock()
		v := e.valveOf(valveOpts{rdb: deadRedis(t), clock: c, apiTaskCount: 4, limits: &HoldLimits{HoldBudget: 6, HoldRate: 20}})
		var res []string
		for i := 0; i < 8; i++ {
			res = append(res, codeOf(v.Check(bg, fmt.Sprintf("c%d", i), fmt.Sprintf("j%d", i), none)))
		}
		require.Equal(t, 5, count(res, "OK"), res)
		require.Equal(t, 3, count(res, "INVENTORY_BUSY"), res)
		c.AddMs(200)                                      // 5/s → one token back
		require.NoError(t, v.Check(bg, "c7", "j7", none)) // j7 got a 503 before: no spacing, no budget spent
		rejects(t, v.Check(bg, "c6", "j6", none), core.ErrInventoryBusy)
	})

	// ---------- M2 / B1: slow Redis is not "Redis down" ----------
	run("ready but slow (Lua 300 ms, timeout 100 ms) → 503 INVENTORY_BUSY; the in-process valve is untouched", func(t *testing.T) {
		sid := e.seedLive(t, liveOpts{})
		a := e.admit(t, admitOpts{sessionID: sid})
		r, _ := e.slowRedis(t, 300*time.Millisecond)
		v := e.valveOf(valveOpts{rdb: r, timeout: 100 * time.Millisecond})
		we := rejects(t, v.Check(bg, a.cid, a.jti, none), core.ErrInventoryBusy)
		require.Equal(t, map[string]any{"retryAfterS": 1}, we.Details)
		require.False(t, v.localTouched())
	})
	// TS "5 slow failures within 2 s open the breaker: the next check runs in process" is inverted by B1:
	// timeouts never feed the breaker, so the 5th and later slow checks stay INVENTORY_BUSY.
	run("B1: 5+ slow failures within 2 s do not open the breaker; still INVENTORY_BUSY, never in process", func(t *testing.T) {
		sid := e.seedLive(t, liveOpts{})
		a := e.admit(t, admitOpts{sessionID: sid})
		r, _ := e.slowRedis(t, 300*time.Millisecond)
		v := e.valveOf(valveOpts{rdb: r, timeout: 50 * time.Millisecond})
		for i := 0; i < 8; i++ {
			rejects(t, v.Check(bg, a.cid, a.jti, none), core.ErrInventoryBusy)
		}
		require.False(t, v.breaker.IsOpen())
		require.False(t, v.localTouched())
	})
	run("connection gone (client closed) → in-process fallback is still used", func(t *testing.T) {
		r := e.killableRedis(t)
		v := e.valveOf(valveOpts{rdb: r, timeout: 100 * time.Millisecond})
		require.NoError(t, r.Close())
		require.NoError(t, v.Check(bg, "c1", uuid.NewString(), none))
		require.True(t, v.localTouched())
	})
	run("revocation: slow Redis uses the PG list only while it is < 5 s old, else fails closed", func(t *testing.T) {
		sid := e.seedLive(t, liveOpts{})
		a := e.admit(t, admitOpts{sessionID: sid})
		c := newFakeClock()
		r, h := e.slowRedis(t, 300*time.Millisecond)
		rc := NewRevocationChecker(RevocationOptions{Redis: r, Pool: e.pool, Directory: e.dirOf(e.pool), Now: c.Now, Cache: 0, PgRefresh: 30 * time.Second,
			RedisTimeout: 100 * time.Millisecond})
		// no PG list yet → unknown (503), even though PG is reachable: never a list up to 30 s stale
		_, err := rc.IsRevoked(bg, a.jti, a.cid, sid, false)
		require.ErrorIs(t, err, ErrRevocationUnknown)
		h.set(false)
		revoked, err := rc.IsRevoked(bg, a.jti, a.cid, sid, true) // loads the PG list
		require.NoError(t, err)
		require.False(t, revoked)
		h.set(true)
		c.AddMs(4_000)
		revoked, err = rc.IsRevoked(bg, a.jti, a.cid, sid, false) // list 4 s old: used
		require.NoError(t, err)
		require.False(t, revoked)
		c.AddMs(2_000)
		_, err = rc.IsRevoked(bg, a.jti, a.cid, sid, false)
		require.ErrorIs(t, err, ErrRevocationUnknown)
		require.False(t, rc.breaker.IsOpen()) // B1: the timeouts never reached the breaker
	})
	run("B1: revocation timeouts never open the breaker nor switch to the PG list", func(t *testing.T) {
		sid := e.seedLive(t, liveOpts{})
		a := e.admit(t, admitOpts{sessionID: sid})
		r, _ := e.slowRedis(t, 300*time.Millisecond)
		rc := NewRevocationChecker(RevocationOptions{Redis: r, Pool: e.pool, Directory: e.dirOf(e.pool), Cache: 0, PgRefresh: 30 * time.Second,
			RedisTimeout: 50 * time.Millisecond})
		for i := 0; i < 8; i++ {
			_, err := rc.IsRevoked(bg, a.jti, a.cid, sid, false)
			require.ErrorIs(t, err, ErrRevocationUnknown)
		}
		require.False(t, rc.breaker.IsOpen())
	})

}

// TestValveTimeoutNeverFallsBack (B1): Redis paused (CLIENT PAUSE 2000) with the guard's 250 ms timeout:
// 50+ checks → all INVENTORY_BUSY, the breaker stays closed, the in-process valve is untouched.
func TestValveTimeoutNeverFallsBack(t *testing.T) {
	e := startEnv(t)
	none := HoldCheckOpts{}
	sid := e.seedLive(t, liveOpts{})
	var adms []admission
	for i := 0; i < 50; i++ {
		adms = append(adms, e.admit(t, admitOpts{sessionID: sid}))
	}
	r := clientOf(t, e.redisURL)
	v := e.valveOf(valveOpts{rdb: r, timeout: 250 * time.Millisecond})
	require.NoError(t, v.Check(bg, adms[0].cid, adms[0].jti, none)) // script loaded, connection ready
	admin := clientOf(t, e.redisURL)
	require.NoError(t, admin.Do(bg, "CLIENT", "PAUSE", "2000").Err())
	start := time.Now()
	res := make([]string, 49)
	var wg sync.WaitGroup
	for i, a := range adms[1:] {
		wg.Add(1)
		go func() { defer wg.Done(); res[i] = codeOf(v.Check(bg, a.cid, a.jti, none)) }()
	}
	wg.Wait()
	// and one more sequential wave while the pause lasts: a breaker would have opened by now
	for time.Since(start) < 1_500*time.Millisecond {
		res = append(res, codeOf(v.Check(bg, adms[1].cid, adms[1].jti, none)))
	}
	require.GreaterOrEqual(t, len(res), 50)
	require.Equal(t, len(res), count(res, "INVENTORY_BUSY"), res)
	require.False(t, v.breaker.IsOpen())
	require.False(t, v.localTouched())
	time.Sleep(time.Until(start.Add(2_100 * time.Millisecond)))
	// the pause is over: Redis answers again, through Redis (bucket2), not in process
	last := e.admit(t, admitOpts{sessionID: sid})
	require.NoError(t, v.Check(bg, last.cid, last.jti, none))
	require.False(t, v.localTouched())
}

// TestValveOOMFailsClosed (B1, chaos CH-13): Redis at maxmemory refuses hold_budget.lua with "OOM command
// not allowed". The connection is alive, so this is not "down": valve 2 answers INVENTORY_BUSY (503 with
// Retry-After), the breaker stays closed and the in-process valve is untouched.
func TestValveOOMFailsClosed(t *testing.T) {
	e := startEnv(t)
	sid := e.seedLive(t, liveOpts{})
	a := e.admit(t, admitOpts{sessionID: sid})
	r := clientOf(t, e.redisURL)
	v := e.valveOf(valveOpts{rdb: r})
	admin := clientOf(t, e.redisURL)
	require.NoError(t, admin.ConfigSet(bg, "maxmemory-policy", "noeviction").Err())
	require.NoError(t, admin.ConfigSet(bg, "maxmemory", "1").Err())
	defer func() { require.NoError(t, admin.ConfigSet(bg, "maxmemory", "0").Err()) }()
	for i := 0; i < 20; i++ {
		require.Equal(t, "INVENTORY_BUSY", codeOf(v.Check(bg, a.cid, a.jti, HoldCheckOpts{})))
	}
	require.False(t, v.breaker.IsOpen())
	require.False(t, v.localTouched())
}

// TestValveConnectionDownFallsBack: Redis container stopped → in-process valve, ≤ holdRate/apiTaskCount
// holds per second.
func TestValveConnectionDownFallsBack(t *testing.T) {
	url, stop := testkit.StartRedisStoppable(t)
	r := clientOf(t, url)
	require.NoError(t, r.Ping(bg).Err())
	c := newFakeClock()
	v := NewHoldValve(HoldValveOptions{Redis: r, Now: c.Now, TaskCount: func() int { return 4 }, RedisTimeout: 250 * time.Millisecond,
		Limits: func() HoldLimits { return HoldLimits{HoldBudget: 6, HoldRate: 40} }})
	stop()
	perSecond := 40 / 4
	n := 0
	for sec := 0; sec < 3; sec++ {
		var res []string
		for i := 0; i < 3*perSecond; i++ {
			ctx, cancel := context.WithTimeout(bg, 2*time.Second)
			res = append(res, codeOf(v.Check(ctx, fmt.Sprintf("c%d", n), fmt.Sprintf("j%d", n), HoldCheckOpts{})))
			cancel()
			n++
		}
		require.Equal(t, perSecond, count(res, "OK"), "second %d: %v", sec, res)
		require.Equal(t, 2*perSecond, count(res, "INVENTORY_BUSY"), "second %d: %v", sec, res)
		c.Add(time.Second)
	}
	require.True(t, v.localTouched())
}
