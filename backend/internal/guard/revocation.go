package guard

import (
	"context"
	"errors"
	"log/slog"
	"strings"
	"sync"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/redis/go-redis/v9"

	"github.com/dticket/backend/internal/wr/core"
)

// ErrRevocationUnknown: neither Redis nor PG could say whether the admission is revoked. The guard fails
// closed (503).
var ErrRevocationUnknown = errors.New("revocation state unknown")

// slowPgMaxAge (M2): Redis slow (not down): the PG list stands in only while it is this fresh.
const slowPgMaxAge = 5 * time.Second

type RevocationOptions struct {
	Redis redis.UniversalClient
	Pool  *pgxpool.Pool
	Qid   string // default "main"
	Now   func() time.Time
	// Cache: per-value cache of rv:{jti} / rvc:{cid} (0 = none; the guard uses 1 s).
	Cache time.Duration
	// PgRefresh: refresh period of the PG fallback list (0 = every call; the guard uses 30 s).
	PgRefresh time.Duration
	// RedisTimeout of the MGET (default 250 ms).
	RedisTimeout time.Duration
	// MaxCached bounds the per-value cache; it is cleared when it grows past this (default 100 000).
	MaxCached int
	// Breaker shared with the other guard parts (New); default: one of its own.
	Breaker *Breaker
	Log     *slog.Logger
}

type pgSet struct {
	at        time.Time
	sessionID string
	cids      map[string]bool
	jtis      map[string]bool
}

func (s *pgSet) has(jti, cid string) bool {
	return s.jtis[strings.ToLower(jti)] || s.cids[strings.ToLower(cid)]
}

type cachedRv struct {
	at      time.Time
	revoked bool
}

// RevocationChecker: §7.9 step 4: rv:{jti}, rvc:{sub}; Redis down → in-memory list loaded from PG every
// PgRefresh. B1: only a Redis that is really down (classify, or an open breaker) moves to the PG list; a
// slow one may use an already loaded list < 5 s old, else fails closed.
type RevocationChecker struct {
	o       RevocationOptions
	k       core.Keys
	breaker *Breaker
	log     *slog.Logger

	mu        sync.Mutex
	cache     map[string]cachedRv
	pg        *pgSet
	pgLoading *pgLoad
}

type pgLoad struct {
	sessionID string
	c         *call[*pgSet]
}

func NewRevocationChecker(o RevocationOptions) *RevocationChecker {
	if o.Qid == "" {
		o.Qid = "main"
	}
	if o.Now == nil {
		o.Now = time.Now
	}
	if o.RedisTimeout <= 0 {
		o.RedisTimeout = 250 * time.Millisecond
	}
	if o.MaxCached <= 0 {
		o.MaxCached = 100_000
	}
	b := o.Breaker
	if b == nil {
		b = NewBreaker(o.Now)
	}
	return &RevocationChecker{o: o, k: core.NewKeys(o.Qid), breaker: b, log: logOrDiscard(o.Log), cache: map[string]cachedRv{}}
}

// IsRevoked: sessionID is the live session, used for the PG list. pgAuthoritative: Redis may be up but its
// rv:/rvc: keys cannot be trusted to be complete (state not read from Redis, RECOVERING, or boot missing
// after a data loss: recovery restores revocations last). Then the PG list is checked as well, and a
// revocation found in either place counts. Errors: ErrRevocationUnknown.
func (r *RevocationChecker) IsRevoked(ctx context.Context, jti, cid, sessionID string, pgAuthoritative bool) (bool, error) {
	now := r.o.Now()
	inPg := func() (bool, error) {
		s, err := r.fromPg(ctx, sessionID, now)
		if err != nil {
			return false, err
		}
		return s.has(jti, cid), nil
	}
	cj, okj := r.fresh("j:"+jti, now)
	cc, okc := r.fresh("c:"+cid, now)
	if (okj && cj) || (okc && cc) {
		return true, nil
	}
	if okj && okc {
		if pgAuthoritative {
			return inPg()
		}
		return false, nil
	}
	if r.breaker.IsOpen() {
		return inPg()
	}
	v, err := withTimeout(ctx, r.o.RedisTimeout, "revocation read", func(ctx context.Context) ([]any, error) {
		return r.o.Redis.MGet(ctx, r.k.RvJti(jti), r.k.RvCid(cid)).Result()
	})
	if err != nil {
		down, _ := classify(err)
		if down {
			r.breaker.Failure()
		}
		if down || r.breaker.IsOpen() {
			r.log.Warn("admission guard: Redis unreachable, revocation from PG list", "err", err.Error())
			return inPg()
		}
		// M2 / B1: alive but slow. A list up to 30 s old would miss a fresh revoke: only a recent one will do
		r.mu.Lock()
		cur := r.pg
		r.mu.Unlock()
		if cur != nil && cur.sessionID == sessionID && now.Sub(cur.at) < slowPgMaxAge {
			return cur.has(jti, cid), nil
		}
		r.log.Warn("admission guard: Redis slow and no fresh PG revocation list: fail closed", "err", err.Error())
		return false, ErrRevocationUnknown
	}
	r.breaker.Success()
	rj, rc := v[0] != nil, v[1] != nil
	r.mu.Lock()
	if len(r.cache) > r.o.MaxCached {
		r.cache = map[string]cachedRv{}
	}
	r.cache["j:"+jti] = cachedRv{at: now, revoked: rj}
	r.cache["c:"+cid] = cachedRv{at: now, revoked: rc}
	r.mu.Unlock()
	if rj || rc {
		return true, nil
	}
	if pgAuthoritative {
		return inPg()
	}
	return false, nil
}

func (r *RevocationChecker) fresh(key string, now time.Time) (revoked, ok bool) {
	r.mu.Lock()
	defer r.mu.Unlock()
	c, found := r.cache[key]
	if !found || now.Sub(c.at) >= r.o.Cache {
		return false, false
	}
	return c.revoked, true
}

func (r *RevocationChecker) fromPg(ctx context.Context, sessionID string, now time.Time) (*pgSet, error) {
	r.mu.Lock()
	cur := r.pg
	if cur != nil && cur.sessionID == sessionID && now.Sub(cur.at) < r.o.PgRefresh {
		r.mu.Unlock()
		return cur, nil
	}
	if sessionID == "" {
		r.mu.Unlock()
		return r.loadPg(ctx, sessionID, now, cur)
	}
	// single flight per session: one PG load serves every request waiting on it
	if l := r.pgLoading; l != nil && l.sessionID == sessionID {
		r.mu.Unlock()
		return l.c.wait(ctx)
	}
	l := &pgLoad{sessionID: sessionID, c: newCall[*pgSet]()}
	r.pgLoading = l
	r.mu.Unlock()
	go func() {
		s, err := r.loadPg(ctx, sessionID, now, cur)
		r.mu.Lock()
		if r.pgLoading == l {
			r.pgLoading = nil
		}
		r.mu.Unlock()
		l.c.finish(s, err)
	}()
	return l.c.wait(ctx)
}

func (r *RevocationChecker) loadPg(ctx context.Context, sessionID string, now time.Time, cur *pgSet) (*pgSet, error) {
	next, err := r.queryPg(ctx, sessionID, now)
	if err != nil {
		// a stale list of the same session beats nothing; with none we cannot tell → fail closed
		if cur != nil && cur.sessionID == sessionID {
			return cur, nil
		}
		r.log.Error("admission guard: revocation list unavailable", "err", err.Error())
		return nil, ErrRevocationUnknown
	}
	r.mu.Lock()
	r.pg = next
	r.mu.Unlock()
	return next, nil
}

func (r *RevocationChecker) queryPg(ctx context.Context, sessionID string, now time.Time) (*pgSet, error) {
	if sessionID == "" {
		return nil, errors.New("no live session id")
	}
	ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), pgLoadTimeout)
	defer cancel()
	ids := func(sql string) (map[string]bool, error) {
		rows, err := r.o.Pool.Query(ctx, sql, sessionID)
		if err != nil {
			return nil, err
		}
		defer rows.Close()
		out := map[string]bool{}
		for rows.Next() {
			var id string
			if err := rows.Scan(&id); err != nil {
				return nil, err
			}
			out[strings.ToLower(id)] = true
		}
		return out, rows.Err()
	}
	cids, err := ids(`SELECT customer_id::text FROM public.waiting_room_revocation WHERE session_id = $1`)
	if err != nil {
		return nil, err
	}
	jtis, err := ids(`SELECT jti::text FROM public.waiting_room_admission WHERE session_id = $1 AND revoked_at IS NOT NULL`)
	if err != nil {
		return nil, err
	}
	return &pgSet{at: now, sessionID: sessionID, cids: cids, jtis: jtis}, nil
}
