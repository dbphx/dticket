// Package blocklist is the customer block check shared by every buyer-token verifier: identity (/v1/me),
// the api (BuyerAuth) and the queue (join, redeem, /me). Identity's customer.status = 'locked' is the source
// of truth:
//   - each process keeps the set of locked customers in memory, refreshed every RefreshEvery from the copy
//     it owns (Run, a LockedSource: identity's table, commerce's customer_proj, or identity's
//     ListLockedCustomers over gRPC), so a lost Redis key (FLUSHALL, failover, restart without AOF) never
//     unblocks anyone (round 5 I5); a failed refresh keeps the last set;
//   - the Redis key id:blocked:{cid} (no TTL), written by identity's block, makes a block effective in every
//     process within CacheTTL, before the next refresh;
//   - with Redis down the check reads its source for that customer (StatusSource), else the last set.
package blocklist

import (
	"context"
	"errors"
	"log/slog"
	"strings"
	"sync"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/redis/go-redis/v9"
)

// KeyPrefix + cid is the marker (session-independent, no TTL).
const KeyPrefix = "id:blocked:"

// CacheTTL bounds how long a decision is reused in process.
const CacheTTL = time.Second

// RefreshEvery: how often Run reloads the locked set from its source.
const RefreshEvery = 2 * time.Second

func Key(cid string) string { return KeyPrefix + cid }

// Mark sets the marker.
func Mark(ctx context.Context, rdb redis.Cmdable, cid string) error {
	return rdb.Set(ctx, Key(cid), "1", 0).Err()
}

// Unmark clears the marker.
func Unmark(ctx context.Context, rdb redis.Cmdable, cid string) error {
	return rdb.Del(ctx, Key(cid)).Err()
}

type Options struct {
	Redis redis.Cmdable
	// Source is where the locked set comes from (nil: TableSource on Pool when Pool is set, else none).
	Source LockedSource
	// Pool: shorthand for Source = TableSource{Pool} (identity's own table).
	Pool *pgxpool.Pool
	Now  func() time.Time
	// MaxEntries bounds the cache (default 100 000); a full cache is reset.
	MaxEntries int
	Log        *slog.Logger
}

type entry struct {
	at      time.Time
	blocked bool
}

// Checker answers "is this customer blocked?" with a ≤ 1 s in-process cache.
type Checker struct {
	o      Options
	mu     sync.Mutex
	cache  map[string]entry
	locked map[string]struct{} // from the source (Refresh); nil until the first refresh
}

func New(o Options) *Checker {
	if o.Now == nil {
		o.Now = time.Now
	}
	if o.MaxEntries <= 0 {
		o.MaxEntries = 100_000
	}
	if o.Log == nil {
		o.Log = slog.New(slog.DiscardHandler)
	}
	if o.Source == nil && o.Pool != nil {
		o.Source = TableSource{Pool: o.Pool}
	}
	return &Checker{o: o, cache: map[string]entry{}}
}

// Refresh reloads the locked set from the source. On error the previous set is kept.
func (c *Checker) Refresh(ctx context.Context) error {
	if c.o.Source == nil {
		return nil
	}
	set, err := c.o.Source.Locked(ctx)
	if err != nil {
		return err
	}
	c.mu.Lock()
	c.locked = set
	c.mu.Unlock()
	return nil
}

// Run refreshes the locked set now and every RefreshEvery until ctx ends.
func (c *Checker) Run(ctx context.Context) {
	t := time.NewTicker(RefreshEvery)
	defer t.Stop()
	for {
		rctx, cancel := context.WithTimeout(ctx, RefreshEvery)
		if err := c.Refresh(rctx); err != nil && ctx.Err() == nil {
			c.o.Log.Warn("blocklist refresh failed; keeping the previous set", "err", err.Error())
		}
		cancel()
		select {
		case <-ctx.Done():
			return
		case <-t.C:
		}
	}
}

// Blocked: the locked set, then the Redis marker; when Redis fails, the source's answer for this customer
// (StatusSource), else the last locked set. An error only when Redis fails and nothing else can answer.
func (c *Checker) Blocked(ctx context.Context, cid string) (bool, error) {
	if _, err := uuid.Parse(cid); err != nil {
		return false, nil
	}
	cid = strings.ToLower(cid)
	now := c.o.Now()
	c.mu.Lock()
	if _, locked := c.locked[cid]; locked {
		c.mu.Unlock()
		return true, nil
	}
	if e, ok := c.cache[cid]; ok && now.Sub(e.at) < CacheTTL {
		c.mu.Unlock()
		return e.blocked, nil
	}
	c.mu.Unlock()
	n, err := c.o.Redis.Exists(ctx, Key(cid)).Result()
	blocked := n > 0
	if err != nil {
		switch src := c.o.Source.(type) {
		case StatusSource:
			b, serr := src.IsLocked(ctx, cid)
			if serr != nil {
				return false, errors.Join(err, serr)
			}
			blocked = b
		default:
			c.mu.Lock()
			loaded := c.locked != nil
			c.mu.Unlock()
			if !loaded {
				return false, err
			}
			blocked = false // not in the last set (checked above)
		}
	}
	c.mu.Lock()
	if len(c.cache) >= c.o.MaxEntries {
		c.cache = map[string]entry{}
	}
	c.cache[cid] = entry{at: now, blocked: blocked}
	c.mu.Unlock()
	return blocked, nil
}
