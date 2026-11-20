// Package blocklist is the customer block marker shared by the api (BuyerAuth), identity and the queue
// (round 4 I2). PG customer.status = 'locked' is the source of truth; the Redis key id:blocked:{cid} (no TTL)
// is the fast path every request reads. The admin block / unblock endpoints write both.
package blocklist

import (
	"context"
	"errors"
	"sync"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/redis/go-redis/v9"
)

// KeyPrefix + cid is the marker (session-independent, no TTL).
const KeyPrefix = "id:blocked:"

// CacheTTL bounds how long a decision is reused in process.
const CacheTTL = time.Second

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
	// Pool: the fallback when Redis cannot answer (nil = none: a Redis error is returned).
	Pool *pgxpool.Pool
	Now  func() time.Time
	// MaxEntries bounds the cache (default 100 000); a full cache is reset.
	MaxEntries int
}

type entry struct {
	at      time.Time
	blocked bool
}

// Checker answers "is this customer blocked?" with a ≤ 1 s in-process cache.
type Checker struct {
	o     Options
	mu    sync.Mutex
	cache map[string]entry
}

func New(o Options) *Checker {
	if o.Now == nil {
		o.Now = time.Now
	}
	if o.MaxEntries <= 0 {
		o.MaxEntries = 100_000
	}
	return &Checker{o: o, cache: map[string]entry{}}
}

// Blocked: the Redis marker; when Redis fails, PG customer.status = 'locked'. An error only when both fail.
func (c *Checker) Blocked(ctx context.Context, cid string) (bool, error) {
	if _, err := uuid.Parse(cid); err != nil {
		return false, nil
	}
	now := c.o.Now()
	c.mu.Lock()
	if e, ok := c.cache[cid]; ok && now.Sub(e.at) < CacheTTL {
		c.mu.Unlock()
		return e.blocked, nil
	}
	c.mu.Unlock()
	n, err := c.o.Redis.Exists(ctx, Key(cid)).Result()
	blocked := n > 0
	if err != nil {
		if c.o.Pool == nil {
			return false, err
		}
		var status string
		perr := c.o.Pool.QueryRow(ctx, `SELECT status FROM customer WHERE id = $1`, cid).Scan(&status)
		switch {
		case errors.Is(perr, pgx.ErrNoRows):
			blocked = false
		case perr != nil:
			return false, errors.Join(err, perr)
		default:
			blocked = status == "locked"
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
