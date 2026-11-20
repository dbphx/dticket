package controller

import (
	"context"
	"sync"
	"time"

	"github.com/google/uuid"

	"github.com/dticket/backend/internal/wr/core"
	"github.com/dticket/backend/internal/wr/pg"
	"github.com/dticket/backend/internal/wr/store"
)

// Redis → PG ticket reconcile (chaos CH-14).
//
// queue-http persists tickets through a 1 s in-memory buffer (TicketWriter). If that process dies, the
// rows in its buffer exist only in Redis; if Redis is then lost too, recovery (§9.1) rebuilds from PG
// without them. Every entry write records the cid in the change feed {prefix}touched (touch, common.lua),
// and the leader upserts the entries changed since its last pass into waiting_room_ticket every
// everyNTicks ticks, through the writer's idempotent upsert (an older updated_at never overwrites a newer
// row). After a hard kill of a queue-http PG is therefore at most one pass (≈ 5 s) behind Redis; a Redis
// loss inside that window can still lose the newest rows.
const (
	// reconcileLookback: a new leader starts this far back (Redis TIME), covering the passes the previous
	// leader may have missed before it died.
	reconcileLookback = 60 * time.Second
	// reconcileKeep: feed members older than this before the last pass's newest stamp are trimmed.
	reconcileKeep  = 10 * time.Minute
	reconcileBatch = 500
)

type reconcileCursor struct {
	mu    sync.Mutex
	since int64 // Redis TIME ms; 0 = not set in this leadership
}

func (r *reconcileCursor) get() int64 {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.since
}

func (r *reconcileCursor) set(v int64) {
	r.mu.Lock()
	r.since = v
	r.mu.Unlock()
}

// ReconcileTickets runs one Redis → PG pass and returns the number of rows sent to PG. Only the leader
// writes, only for a live session that is not RECOVERING (then Redis is being rebuilt from PG). A PG
// failure leaves the cursor where it was, so the next pass retries the same entries.
func (c *Controller) ReconcileTickets(ctx context.Context) (int, error) {
	if !c.IsLeader() {
		return 0, nil
	}
	cfg, err := c.store.ReadCfg(ctx)
	if err != nil || cfg == nil || cfg.SessionID == "" || cfg.State == core.StateRecovering || cfg.State == core.StateOff {
		return 0, err
	}
	since := c.reconcile.get()
	if since == 0 {
		now, err := c.store.RedisTimeMs(ctx)
		if err != nil {
			return 0, err
		}
		since = now - reconcileLookback.Milliseconds()
	}
	cids, newest, err := c.store.TouchedSince(ctx, since)
	if err != nil {
		return 0, err
	}
	written := 0
	for start := 0; start < len(cids); start += reconcileBatch {
		batch := cids[start:min(start+reconcileBatch, len(cids))]
		entries, err := c.store.GetEntries(ctx, batch)
		if err != nil {
			return written, err
		}
		rows := make([]pg.TicketRow, 0, len(batch))
		for i, e := range entries {
			if row, ok := reconcileRow(batch[i], e); ok {
				rows = append(rows, row)
			}
		}
		if err := c.repo.UpsertTicketsSync(ctx, cfg.SessionID, rows); err != nil {
			return written, err
		}
		written += len(rows)
	}
	if newest > 0 {
		// inclusive next time: a script that runs after this read stamps a time >= newest
		c.reconcile.set(newest)
		if err := c.store.TrimTouched(ctx, newest-reconcileKeep.Milliseconds()); err != nil {
			c.log.Warn("ticket reconcile: feed trim failed", "err", err)
		}
	} else {
		c.reconcile.set(since)
	}
	return written, nil
}

// reconcileRow maps an entry to its ticket row. Skipped: a gone entry, one without a stamp, a cid PG
// cannot store, and a reservation in flight (ADMITTED without its JWT: commit or rollback touches it
// again; PG must not hold an ADMITTED ticket without its admission row).
func reconcileRow(cid string, e *store.Entry) (pg.TicketRow, bool) {
	if e == nil || e.UpdatedAt <= 0 || e.Status == "" {
		return pg.TicketRow{}, false
	}
	if e.Status == core.EntryAdmitted && e.AdmJwt == nil {
		return pg.TicketRow{}, false
	}
	if _, err := uuid.Parse(cid); err != nil {
		return pg.TicketRow{}, false
	}
	at := time.UnixMilli(e.UpdatedAt)
	// joined_at is written on INSERT only: for a row the writer never flushed, the entry's stamp
	return pg.TicketRow{CustomerID: cid, Seq: e.Seq, Status: e.Status, FirstTryAtClock: e.FirstTryAt,
		JoinedAt: at, UpdatedAt: at}, true
}

// kickReconcile starts a pass in the background unless one is running (a pass after an opening can read
// 10^5 entries; the tick never waits for it).
func (c *Controller) kickReconcile() {
	if !c.reconcileInFlight.CompareAndSwap(false, true) {
		return
	}
	c.runJob(&c.reconcileInFlight, "ticket reconcile", nil, func(ctx context.Context) error {
		_, err := c.ReconcileTickets(ctx)
		return err
	})
}
