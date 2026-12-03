package guard

import (
	"container/list"
	"context"
	"errors"
	"fmt"
	"log/slog"
	"math"
	"strconv"
	"sync"
	"time"

	"github.com/redis/go-redis/v9"

	"github.com/dticket/backend/internal/contracts/wrredis"
	"github.com/dticket/backend/internal/wr/core"
)

// holdBudgetScript is hold_budget.lua from the shared Redis contract (internal/contracts/wrredis, owned by the
// waiting room): it writes holdsUsed / lastHoldAt / lastHoldJti to the queue's e:{cid} hash, which the
// queue's own Lua reads (TestScriptsHashStable pins its SHA on both sides).
var holdBudgetScript = wrredis.HoldBudget

// errUnexpectedReply: hold_budget.lua answered something this code does not know (script / code drift).
// A bug, not a Redis condition: it never counts as slow or down.
var errUnexpectedReply = errors.New("hold_budget.lua: unexpected reply")

// HoldLimits come from the guard's resolved state (cfg, or the PG session while cfg is missing).
type HoldLimits struct {
	HoldBudget float64
	HoldRate   float64
}

type HoldValveOptions struct {
	Redis redis.UniversalClient
	Qid   string // default "main"
	Now   func() time.Time
	// TaskCount: live replicas sharing holdRate; the in-process global limiter gets holdRate / TaskCount
	// (§7.9 step 6). Must be cheap and never block. nil = 1.
	TaskCount func() int
	// Limits when Check gets none (default holdBudget 6, holdRate 150).
	Limits func() HoldLimits
	// Spacing: minimum gap between two holds of one admission (default 3 s).
	Spacing time.Duration
	// RedisTimeout of the Lua call (default 250 ms).
	RedisTimeout time.Duration
	// LocalMaxEntries bounds the in-process per-jti budget LRU (default 100 000).
	LocalMaxEntries int
	// Breaker shared with the other guard parts (New); default: one of its own.
	Breaker *Breaker
	Log     *slog.Logger
}

type HoldCheckOpts struct {
	// Limits from the guard's resolved state; nil = HoldValveOptions.Limits.
	Limits *HoldLimits
	// Recovering: an entry holding another jti may be a half-restored one (§9.1), so the mismatch is
	// answered with a transient 503 instead of ADMISSION_INVALID.
	Recovering bool
}

type localBudget struct {
	used   float64
	lastAt time.Time // zero = never
}

type bucket struct {
	tokens float64
	ts     time.Time
}

// HoldValve is valve 2 (§7.9 steps 5–6): per admission (hold_budget.lua on e:{sub}) then global (bucket2).
type HoldValve struct {
	o       HoldValveOptions
	k       wrredis.Keys
	breaker *Breaker
	log     *slog.Logger

	mu     sync.Mutex
	local  *lru    // in-process per-admission budget, keyed by jti (Redis down, or e:{sub} missing)
	bucket *bucket // in-process global bucket (Redis down)
}

func NewHoldValve(o HoldValveOptions) *HoldValve {
	if o.Qid == "" {
		o.Qid = "main"
	}
	if o.Now == nil {
		o.Now = time.Now
	}
	if o.Spacing <= 0 {
		o.Spacing = 3 * time.Second
	}
	if o.RedisTimeout <= 0 {
		o.RedisTimeout = 250 * time.Millisecond
	}
	if o.LocalMaxEntries <= 0 {
		o.LocalMaxEntries = 100_000
	}
	b := o.Breaker
	if b == nil {
		b = NewBreaker(o.Now)
	}
	return &HoldValve{o: o, k: wrredis.NewKeys(o.Qid), breaker: b, log: logOrDiscard(o.Log), local: newLru(o.LocalMaxEntries)}
}

// Check returns nil when one hold is granted, else a *core.WrError: HOLD_BUDGET_EXCEEDED {retryAfterMs}
// (nil = budget used up), INVENTORY_BUSY (global bucket empty, Redis slow, or a jti mismatch while
// recovering), or ADMISSION_INVALID (e:{sub} holds another, non-empty jti).
func (v *HoldValve) Check(ctx context.Context, sub, jti string, o HoldCheckOpts) error {
	lim := HoldLimits{HoldBudget: DefaultHoldBudget, HoldRate: DefaultHoldRate}
	if o.Limits != nil {
		lim = *o.Limits
	} else if v.o.Limits != nil {
		lim = v.o.Limits()
	}
	localToken := func() (bool, error) { return v.takeLocalToken(lim), nil }
	// breaker open: Redis counts as down, do not wait on it per request
	if v.breaker.IsOpen() {
		return v.checkLocal(jti, lim, localToken)
	}
	reply, err := v.lua(ctx, sub, jti, false, lim)
	if errors.Is(err, errUnexpectedReply) {
		return err
	}
	if err != nil {
		if !v.down(err) {
			// M2 / B1: alive but slow. The abandoned Lua may still commit, so also taking an in-process
			// token would let holds through on top of bucket2: fail closed instead
			v.log.Warn("admission guard: Redis slow, valve 2 answers INVENTORY_BUSY", "err", err.Error())
			return busy()
		}
		v.log.Warn("admission guard: Redis unreachable, valve 2 in process", "err", err.Error())
		return v.checkLocal(jti, lim, localToken)
	}
	switch reply.status {
	case "OK":
		return nil
	case "BUDGET":
		var ms any
		if reply.arg >= 0 {
			ms = reply.arg
		}
		return core.NewWrError(core.ErrHoldBudgetExceeded, map[string]any{"retryAfterMs": ms})
	case "BUSY":
		return busy()
	case "JTI_MISMATCH":
		if o.Recovering {
			return busy()
		}
		return core.NewWrError(core.ErrAdmissionInvalid, nil)
	case "NO_ENTRY":
		// Redis lost the entry, or holds it without its jti yet (recovery restores it): the budget runs
		// in process, the bucket stays global
		return v.checkLocal(jti, lim, func() (bool, error) {
			r, err := v.lua(ctx, sub, jti, true, lim)
			if errors.Is(err, errUnexpectedReply) {
				return false, err
			}
			if err != nil {
				// slow (not down): no in-process token on top of a Lua that may still commit → 503
				if v.down(err) {
					return v.takeLocalToken(lim), nil
				}
				return false, nil
			}
			return r.status == "OK", nil
		})
	}
	return fmt.Errorf("%w %q", errUnexpectedReply, reply.status)
}

// down: true = Redis is down (in-process fallback allowed). B1: only a connection-class error is
// recorded in the breaker; a timeout is "slow" and leaves it alone.
func (v *HoldValve) down(err error) bool {
	down, _ := classify(err)
	if down {
		v.breaker.Failure()
	}
	return down || v.breaker.IsOpen()
}

type luaReply struct {
	status string
	arg    int64
}

// lua runs hold_budget.lua. NB: withTimeout only stops waiting; a Lua call that times out is not cancelled
// and may still commit in Redis. So a timeout answers 503 (M2 / B1); only a connection that is down (or
// an open breaker) moves to the in-process valve, where an abandoned call can still double-count a hold
// (accepted, §7.9 step 5).
func (v *HoldValve) lua(ctx context.Context, sub, jti string, skipEntry bool, lim HoldLimits) (luaReply, error) {
	skip := "0"
	if skipEntry {
		skip = "1"
	}
	res, err := withTimeout(ctx, v.o.RedisTimeout, "hold_budget.lua", func(ctx context.Context) (any, error) {
		return holdBudgetScript.Run(ctx, v.o.Redis, []string{v.k.Entry(sub), v.k.Bucket2},
			jti, v.k.Prefix, skip, v.o.Spacing.Milliseconds(), fnum(lim.HoldBudget), fnum(lim.HoldRate)).Result()
	})
	if err != nil {
		return luaReply{}, err
	}
	v.breaker.Success()
	arr, ok := res.([]any)
	if !ok || len(arr) == 0 {
		return luaReply{}, fmt.Errorf("%w %v", errUnexpectedReply, res)
	}
	r := luaReply{}
	r.status, _ = arr[0].(string)
	if len(arr) > 1 {
		switch a := arr[1].(type) {
		case int64:
			r.arg = a
		case string:
			r.arg, _ = strconv.ParseInt(a, 10, 64)
		}
	}
	return r, nil
}

func fnum(f float64) string { return strconv.FormatFloat(f, 'f', -1, 64) }

// checkLocal: same rules as the Lua: budget check, then the global token, then commit (no burn on a 503).
func (v *HoldValve) checkLocal(jti string, lim HoldLimits, takeToken func() (bool, error)) error {
	now := v.o.Now()
	v.mu.Lock()
	cur, _ := v.local.get(jti)
	if cur.used >= lim.HoldBudget {
		v.mu.Unlock()
		return core.NewWrError(core.ErrHoldBudgetExceeded, map[string]any{"retryAfterMs": nil})
	}
	if !cur.lastAt.IsZero() && now.Sub(cur.lastAt) < v.o.Spacing {
		v.mu.Unlock()
		return core.NewWrError(core.ErrHoldBudgetExceeded, map[string]any{"retryAfterMs": (v.o.Spacing - now.Sub(cur.lastAt)).Milliseconds()})
	}
	// reserve before the (possibly remote) token take so concurrent calls of one jti see it; refund on a 503
	v.local.set(jti, localBudget{used: cur.used + 1, lastAt: now})
	v.mu.Unlock()
	ok, err := takeToken()
	if err != nil || !ok {
		v.mu.Lock()
		v.local.set(jti, cur)
		v.mu.Unlock()
	}
	if err != nil {
		return err
	}
	if !ok {
		return busy()
	}
	return nil
}

// takeLocalToken: in-process bucket, refill and capacity holdRate / TaskCount().
func (v *HoldValve) takeLocalToken(lim HoldLimits) bool {
	v.mu.Lock()
	defer v.mu.Unlock()
	now := v.o.Now()
	tasks := 1
	if v.o.TaskCount != nil {
		tasks = v.o.TaskCount()
	}
	rate := lim.HoldRate / math.Max(1, float64(tasks))
	b := v.bucket
	if b == nil {
		b = &bucket{tokens: rate, ts: now}
	}
	elapsed := math.Max(0, float64(now.Sub(b.ts).Milliseconds()))
	b.tokens = math.Min(rate, b.tokens+elapsed*rate/1000)
	b.ts = now
	v.bucket = b
	if b.tokens < 1 {
		return false
	}
	b.tokens--
	return true
}

// localTouched: the in-process valve has state (a bucket or a per-jti budget). Tests only.
func (v *HoldValve) localTouched() bool {
	v.mu.Lock()
	defer v.mu.Unlock()
	return v.bucket != nil || v.local.len() > 0
}

// ---------- LRU ----------

// lru: get() moves the key to the front, set() evicts the oldest past max. Callers hold HoldValve.mu.
type lru struct {
	max   int
	ll    *list.List
	items map[string]*list.Element
}

type lruEntry struct {
	key string
	val localBudget
}

func newLru(max int) *lru { return &lru{max: max, ll: list.New(), items: map[string]*list.Element{}} }

func (l *lru) get(k string) (localBudget, bool) {
	e, ok := l.items[k]
	if !ok {
		return localBudget{}, false
	}
	l.ll.MoveToFront(e)
	return e.Value.(*lruEntry).val, true
}

func (l *lru) set(k string, v localBudget) {
	if e, ok := l.items[k]; ok {
		e.Value.(*lruEntry).val = v
		l.ll.MoveToFront(e)
		return
	}
	l.items[k] = l.ll.PushFront(&lruEntry{key: k, val: v})
	for l.ll.Len() > l.max {
		old := l.ll.Back()
		l.ll.Remove(old)
		delete(l.items, old.Value.(*lruEntry).key)
	}
}

func (l *lru) len() int { return l.ll.Len() }
