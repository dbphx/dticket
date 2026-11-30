package guard

import (
	"context"
	"errors"
	"log/slog"
	"math"
	"strconv"
	"sync"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/redis/go-redis/v9"

	"github.com/dticket/backend/internal/wr/core"
)

const (
	DefaultHoldBudget = 6
	DefaultHoldRate   = 150
)

// pgLoadTimeout bounds a shared (single-flight) PG load, which runs detached from the request that started it.
const pgLoadTimeout = 5 * time.Second

// LiveSession is the live session as PG sees it: not ENDED and already past prequeue_at (§7.9 step 1).
type LiveSession struct {
	ID         string
	Epoch      int64
	HoldBudget float64
	HoldRate   float64
}

// LiveSessionReader reads the live session from PG, cached in process. Get fails when PG fails.
type LiveSessionReader struct {
	pool  *pgxpool.Pool
	qid   string
	now   func() time.Time
	cache time.Duration

	mu       sync.Mutex
	cachedAt time.Time
	cached   *LiveSession
	hasCache bool
	flight   *call[*LiveSession]
}

func NewLiveSessionReader(pool *pgxpool.Pool, qid string, now func() time.Time, cache time.Duration) *LiveSessionReader {
	return &LiveSessionReader{pool: pool, qid: qid, now: now, cache: cache}
}

// Get returns the live session, nil when there is none.
func (r *LiveSessionReader) Get(ctx context.Context) (*LiveSession, error) {
	now := r.now()
	r.mu.Lock()
	if r.hasCache && now.Sub(r.cachedAt) < r.cache {
		v := r.cached
		r.mu.Unlock()
		return v, nil
	}
	// single flight: a burst of requests on a cold cache makes one PG query, not one each
	c := r.flight
	if c == nil {
		c = newCall[*LiveSession]()
		r.flight = c
		go func() {
			v, err := r.load(ctx)
			r.mu.Lock()
			if err == nil {
				r.cachedAt, r.cached, r.hasCache = now, v, true
			}
			r.flight = nil
			r.mu.Unlock()
			c.finish(v, err)
		}()
	}
	r.mu.Unlock()
	return c.wait(ctx)
}

func (r *LiveSessionReader) load(ctx context.Context) (*LiveSession, error) {
	ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), pgLoadTimeout)
	defer cancel()
	var s LiveSession
	var hb, hr int
	err := r.pool.QueryRow(ctx, `SELECT id::text, epoch, hold_budget, hold_rate FROM public.waiting_room_session
		WHERE queue_id = $1 AND state <> 'ENDED' AND prequeue_at <= now()
		ORDER BY prequeue_at DESC LIMIT 1`, r.qid).Scan(&s.ID, &s.Epoch, &hb, &hr)
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	s.HoldBudget, s.HoldRate = float64(hb), float64(hr)
	return &s, nil
}

// Source says where a StateSnapshot came from.
type Source string

const (
	// SourceRedis: read from cfg just now (within the state cache).
	SourceRedis Source = "redis"
	// SourceLast: Redis is down; the last gated state read from it (epoch from PG when PG has it).
	SourceLast Source = "last"
	// SourcePG: decided from PG (Redis down before any read, cfg missing, or the last read said OFF).
	SourcePG Source = "pg"
	// SourceUnknown: neither Redis nor PG answered; always gated, epoch only if a previous read had one.
	SourceUnknown Source = "unknown"
)

// StateSnapshot is what the guard knows about the room.
type StateSnapshot struct {
	State      core.WrState
	Epoch      *int64 // nil = unknown
	SessionID  string // "" = unknown
	HoldBudget float64
	HoldRate   float64
	Source     Source
	// BootMissing: wr:{qid}:boot was absent in the same read (SourceRedis only): Redis lost its data and
	// recovery has not finished, so rv:/rvc:/e:{cid} may be missing or partial.
	BootMissing bool
}

type StateResolverOptions struct {
	Redis redis.UniversalClient
	Pool  *pgxpool.Pool
	Qid   string // default "main"
	Now   func() time.Time
	// Cache of the resolved state (0 = none; the guard uses 1 s).
	Cache time.Duration
	// PgCache of the PG live session (0 = none; the guard uses 5 s). Ignored when Sessions is set.
	PgCache time.Duration
	// RedisTimeout of the cfg read (default 250 ms).
	RedisTimeout time.Duration
	Sessions     *LiveSessionReader
	Log          *slog.Logger
}

// StateResolver: §7.9 step 1. Never answers OFF unless Redis cfg says OFF or PG has no live session.
// Any failed cfg read (down, slow or unexpected) uses the fallback (last state read, else PG), as TS and
// §7.9 step 1. The state step feeds no breaker and takes no token, so B1 does not apply here; a result
// from a slow / unexpected failure is not cached, so the next request tries Redis again.
type StateResolver struct {
	o        StateResolverOptions
	k        core.Keys
	sessions *LiveSessionReader
	log      *slog.Logger

	mu       sync.Mutex
	cachedAt time.Time
	cached   *StateSnapshot
	flight   *call[StateSnapshot]
	lastGood *StateSnapshot
}

func NewStateResolver(o StateResolverOptions) *StateResolver {
	if o.Qid == "" {
		o.Qid = "main"
	}
	if o.Now == nil {
		o.Now = time.Now
	}
	if o.RedisTimeout <= 0 {
		o.RedisTimeout = 250 * time.Millisecond
	}
	s := &StateResolver{o: o, k: core.NewKeys(o.Qid), sessions: o.Sessions, log: logOrDiscard(o.Log)}
	if s.sessions == nil {
		s.sessions = NewLiveSessionReader(o.Pool, o.Qid, o.Now, o.PgCache)
	}
	return s
}

// LiveSessions is the PG reader, shared with the revocation fallback.
func (s *StateResolver) LiveSessions() *LiveSessionReader { return s.sessions }

func (s *StateResolver) State(ctx context.Context) (core.WrState, error) {
	snap, err := s.Snapshot(ctx)
	return snap.State, err
}

// Snapshot returns the resolved state. The only error is the caller's context ending while it waits.
func (s *StateResolver) Snapshot(ctx context.Context) (StateSnapshot, error) {
	now := s.o.Now()
	s.mu.Lock()
	if s.cached != nil && now.Sub(s.cachedAt) < s.o.Cache {
		v := *s.cached
		s.mu.Unlock()
		return v, nil
	}
	c := s.flight
	if c == nil {
		c = newCall[StateSnapshot]()
		s.flight = c
		go func() {
			snap, cache := s.resolve(context.WithoutCancel(ctx))
			s.mu.Lock()
			if cache {
				s.cachedAt, s.cached = now, &snap
			}
			s.flight = nil
			s.mu.Unlock()
			c.finish(snap, nil)
		}()
	}
	s.mu.Unlock()
	return c.wait(ctx)
}

type cfgRead struct {
	v    []any
	boot int64
}

// resolve returns the snapshot and whether it may be cached (not after a slow / unexpected Redis failure).
func (s *StateResolver) resolve(ctx context.Context) (StateSnapshot, bool) {
	r, err := withTimeout(ctx, s.o.RedisTimeout, "cfg read", func(ctx context.Context) (cfgRead, error) {
		pipe := s.o.Redis.Pipeline()
		hm := pipe.HMGet(ctx, s.k.Cfg, "state", "epoch", "sessionId", "holdBudget", "holdRate")
		ex := pipe.Exists(ctx, s.k.Boot)
		if _, err := pipe.Exec(ctx); err != nil {
			return cfgRead{}, err
		}
		return cfgRead{v: hm.Val(), boot: ex.Val()}, nil
	})
	if err != nil {
		down, _ := classify(err)
		if down {
			s.log.Warn("admission guard: Redis unreachable, state from fallback", "err", err.Error())
		} else {
			s.log.Warn("admission guard: Redis slow on the cfg read, state from fallback (not cached)", "err", err.Error())
		}
		s.mu.Lock()
		last := s.lastGood
		s.mu.Unlock()
		if last != nil && last.State != core.StateOff {
			// gated a moment ago: stay gated; the epoch follows PG (§7.9 step 3 with Redis down)
			snap := *last
			snap.Source = SourceLast
			if live, err := s.sessions.Get(ctx); err == nil && live != nil {
				ep := live.Epoch
				snap.Epoch, snap.SessionID = &ep, live.ID
			}
			return snap, down
		}
		return s.fromPg(ctx, last), down
	}
	str := func(i int) string {
		if v, ok := r.v[i].(string); ok {
			return v
		}
		return ""
	}
	state := str(0)
	if state == "" {
		s.mu.Lock()
		last := s.lastGood
		s.mu.Unlock()
		return s.fromPg(ctx, last), true // cfg missing: gated iff PG has a live session
	}
	snap := StateSnapshot{
		State: core.WrState(state), SessionID: str(2), Source: SourceRedis, BootMissing: r.boot == 0,
		HoldBudget: num(str(3), DefaultHoldBudget), HoldRate: num(str(4), DefaultHoldRate),
	}
	if ep := num(str(1), math.NaN()); !math.IsNaN(ep) && ep == math.Trunc(ep) {
		v := int64(ep)
		snap.Epoch = &v
	}
	s.mu.Lock()
	cp := snap
	s.lastGood = &cp
	s.mu.Unlock()
	return snap, true
}

func (s *StateResolver) fromPg(ctx context.Context, last *StateSnapshot) StateSnapshot {
	live, err := s.sessions.Get(ctx)
	if err != nil {
		s.log.Error("admission guard: PG unreachable too, gating with no known session", "err", err.Error())
		snap := StateSnapshot{State: core.StateActive, HoldBudget: DefaultHoldBudget, HoldRate: DefaultHoldRate, Source: SourceUnknown}
		if last != nil {
			snap.Epoch, snap.SessionID, snap.HoldBudget, snap.HoldRate = last.Epoch, last.SessionID, last.HoldBudget, last.HoldRate
		}
		return snap
	}
	if live == nil {
		return StateSnapshot{State: core.StateOff, HoldBudget: DefaultHoldBudget, HoldRate: DefaultHoldRate, Source: SourcePG}
	}
	ep := live.Epoch
	return StateSnapshot{State: core.StateActive, Epoch: &ep, SessionID: live.ID, HoldBudget: live.HoldBudget,
		HoldRate: live.HoldRate, Source: SourcePG}
}

// num: TS `Number(v)` with a default for empty / non-finite.
func num(v string, d float64) float64 {
	if v == "" {
		return d
	}
	n, err := strconv.ParseFloat(v, 64)
	if err != nil || math.IsInf(n, 0) || math.IsNaN(n) {
		return d
	}
	return n
}

// ---------- shared helpers ----------

// call is one single-flight computation; waiters stop waiting when their own context ends.
type call[T any] struct {
	done chan struct{}
	v    T
	err  error
}

func newCall[T any]() *call[T] { return &call[T]{done: make(chan struct{})} }

func (c *call[T]) finish(v T, err error) {
	c.v, c.err = v, err
	close(c.done)
}

func (c *call[T]) wait(ctx context.Context) (T, error) {
	select {
	case <-c.done:
		return c.v, c.err
	case <-ctx.Done():
		var zero T
		return zero, ctx.Err()
	}
}

func busy() *core.WrError {
	return core.NewWrError(core.ErrInventoryBusy, map[string]any{"retryAfterS": 1})
}

func logOrDiscard(l *slog.Logger) *slog.Logger {
	if l != nil {
		return l
	}
	return slog.New(slog.DiscardHandler)
}
