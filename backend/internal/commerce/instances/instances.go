// Package instances counts the live commerce replicas with a Postgres heartbeat. The guard's Redis-down hold
// limiter divides holdRate by that count (it used to be the fixed API_TASK_COUNT).
//
// Every statement is a single autocommit statement with no session state, so it is safe behind PgBouncer in
// transaction mode.
package instances

import (
	"context"
	"log/slog"
	"sync/atomic"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"
)

type Options struct {
	Every    time.Duration    // heartbeat period, default 5 s
	Window   time.Duration    // a replica is live when seen within it, default 15 s
	Fallback int              // Count when nothing good is known, default 1
	Now      func() time.Time // clock for the age of the last good count, default time.Now
	Log      *slog.Logger     // optional
}

type reading struct {
	n  int
	at time.Time
}

type Counter struct {
	pool *pgxpool.Pool
	id   string
	o    Options
	last atomic.Pointer[reading] // nil until the first good count
}

func New(pool *pgxpool.Pool, instanceID string, o Options) *Counter {
	if o.Every <= 0 {
		o.Every = 5 * time.Second
	}
	if o.Window <= 0 {
		o.Window = 15 * time.Second
	}
	if o.Fallback < 1 {
		o.Fallback = 1
	}
	if o.Now == nil {
		o.Now = time.Now
	}
	if o.Log == nil {
		o.Log = slog.New(slog.DiscardHandler)
	}
	return &Counter{pool: pool, id: instanceID, o: o}
}

// Count reads an atomic only: never a query, never blocks. No good count yet, or the last one older than
// 2×Window, gives Fallback; always >= 1.
func (c *Counter) Count() int {
	r := c.last.Load()
	if r == nil || c.o.Now().Sub(r.at) > 2*c.o.Window {
		return c.o.Fallback
	}
	return max(1, r.n)
}

// beat upserts this replica's row and counts the live ones; one round of Run.
func (c *Counter) beat(ctx context.Context) error {
	if _, err := c.pool.Exec(ctx,
		`INSERT INTO commerce.instance_heartbeat (instance_id, seen_at) VALUES ($1, now())
		 ON CONFLICT (instance_id) DO UPDATE SET seen_at = EXCLUDED.seen_at`, c.id); err != nil {
		return err
	}
	var n int
	if err := c.pool.QueryRow(ctx,
		`SELECT count(*) FROM commerce.instance_heartbeat WHERE seen_at > now() - make_interval(secs => $1)`,
		c.o.Window.Seconds()).Scan(&n); err != nil {
		return err
	}
	c.last.Store(&reading{n: n, at: c.o.Now()})
	return nil
}

// Run beats every Options.Every until ctx ends, logging `commerce replicas` whenever the count changes.
func (c *Counter) Run(ctx context.Context) {
	prev := -1
	round := func() {
		cctx, cancel := context.WithTimeout(ctx, c.o.Every)
		defer cancel()
		if err := c.beat(cctx); err != nil && ctx.Err() == nil {
			c.o.Log.Warn("commerce replica heartbeat failed", "err", err.Error(), "count", c.Count())
		}
		if n := c.Count(); n != prev {
			prev = n
			c.o.Log.Info("commerce replicas", "count", n)
		}
	}
	round()
	t := time.NewTicker(c.o.Every)
	defer t.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-t.C:
			round()
		}
	}
}

// Cleanup deletes the rows not seen for an hour.
func (c *Counter) Cleanup(ctx context.Context) error {
	_, err := c.pool.Exec(ctx, `DELETE FROM commerce.instance_heartbeat WHERE seen_at < now() - interval '1 hour'`)
	return err
}
