package controller

import (
	"context"
	"errors"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgconn"

	"github.com/dticket/backend/internal/wr/core"
	"github.com/dticket/backend/internal/wr/pg"
	"github.com/dticket/backend/internal/wr/store"
)

// Redis → PG ticket reconcile (chaos CH-14).
//
// queue-http persists tickets through a 1 s in-memory buffer (TicketWriter). If that process dies, the
// rows in its buffer exist only in Redis; if Redis is then lost too, recovery (§9.1) rebuilds from PG
// without them. Every entry write records the cid in the change feed {prefix}touched (touch, common.lua),
// and the leader upserts the entries changed since its cursor into waiting_room_ticket every everyNTicks
// ticks, through the writer's idempotent upsert (an older updated_at never overwrites a newer row, an
// identical row is not rewritten).
//
// A pass is paged (reconcilePage members per ZRANGE … LIMIT) and bounded (reconcileMaxPages); the
// cursor (score, member) is persisted in Redis after each page, leader- and session-gated, so a failed
// page keeps the pages before it, a new leader resumes exactly where the old one stopped, and a pass never
// writes one session's entries under another's id. In steady state PG is at most one period (≈ 5 s) behind
// Redis; a backlog (an opening touches every entry) drains at reconcileMaxPages × reconcilePage per period.
// A Redis loss within that lag of a queue-http hard kill can still lose that instance's newest rows.
var (
	reconcilePage     = 500
	reconcileMaxPages = 40 // ≤ 20 000 entries per pass; the next kick continues (vars: tests shrink them)
)

const (
	// reconcileOverlap: at the end of the feed the next pass re-reads the last second. Two scripts in the
	// same ms are ordered by member, not by commit, so one committed after a page may sort before its cursor.
	reconcileOverlap = time.Second
	// reconcileKeep: feed members older than this before the end of a pass are trimmed.
	reconcileKeep = 10 * time.Minute
)

// ReconcileTickets runs one Redis → PG pass and returns the number of rows sent to PG. Only the leader
// writes, only for a live session that is not RECOVERING (then Redis is being rebuilt from PG), and only
// while cfg still names the session (and epoch) the pass started with, checked right before each upsert.
// A pass that finds the feed's head and size unchanged since the last caught-up pass reads nothing.
// Failures keep the cursor before the failing page (see upsertReconciled).
func (c *Controller) ReconcileTickets(ctx context.Context) (int, error) {
	if !c.IsLeader() {
		return 0, nil
	}
	cfg, err := c.store.ReadCfg(ctx)
	if err != nil || !reconcilable(cfg) {
		return 0, err
	}
	sid, epoch := cfg.SessionID, cfg.Epoch
	cur, have, err := c.store.ReconcileCursor(ctx)
	if err != nil {
		return 0, err
	}
	head, card, err := c.store.FeedHead(ctx)
	if err != nil {
		return 0, err
	}
	if have && cur.HeadMs > 0 && cur.HeadMs == head && cur.Card == card {
		return 0, nil // caught up and nothing written since
	}
	cur.HeadMs, cur.Card = 0, 0
	startMs := cur.Ms
	written := 0
	var lastMs int64
	for range reconcileMaxPages {
		page, err := c.store.TouchedPage(ctx, cur, int64(reconcilePage))
		if err != nil {
			return written, err
		}
		if len(page) == 0 {
			// caught up: next time re-read the last second only if something was written meanwhile
			end := cur
			if lastMs > 0 {
				end = store.TouchedCursor{Ms: lastMs - reconcileOverlap.Milliseconds()}
				if err := c.store.TrimTouched(ctx, lastMs-reconcileKeep.Milliseconds()); err != nil {
					c.log.Warn("ticket reconcile: feed trim failed", "err", err)
				}
			}
			end.HeadMs, end.Card = head, card // as measured before this pass read anything
			return written, c.store.SetReconcileCursor(ctx, c.ID(), sid, end)
		}
		cids := make([]string, len(page))
		for i, m := range page {
			cids[i] = m.Cid
		}
		entries, err := c.store.GetEntries(ctx, cids)
		if err != nil {
			return written, err
		}
		// M3: one pass, one session; checked after reading the entries, right before writing them
		now, err := c.store.ReadCfg(ctx)
		if err != nil {
			return written, err
		}
		if !reconcilable(now) || now.SessionID != sid || now.Epoch != epoch {
			return written, nil
		}
		rows := make([]pg.TicketRow, 0, len(page))
		for i, e := range entries {
			if row, ok := reconcileRow(cids[i], e); ok {
				rows = append(rows, row)
			}
		}
		n, err := c.upsertReconciled(ctx, sid, rows)
		written += n
		if err != nil {
			return written, err
		}
		last := page[len(page)-1]
		cur = store.TouchedCursor{Ms: last.Ms, Cid: last.Cid}
		lastMs = last.Ms
		if err := c.store.SetReconcileCursor(ctx, c.ID(), sid, cur); err != nil {
			return written, err
		}
	}
	// page budget used. A script that ran in the cursor's ms after a page was read may sort before the
	// cursor's member: the next pass re-reads that whole ms (Cid ""). Not if this pass never left the ms
	// it started in (one ms holding more than a pass), or it would read the same members forever.
	if lastMs > startMs {
		if err := c.store.SetReconcileCursor(ctx, c.ID(), sid, store.TouchedCursor{Ms: lastMs}); err != nil {
			return written, err
		}
	}
	return written, nil
}

func reconcilable(cfg *store.WrCfg) bool {
	return cfg != nil && cfg.SessionID != "" && cfg.State != core.StateRecovering && cfg.State != core.StateOff
}

// upsertReconciled writes one page. Anything but a per-row data error (class 22, class 23 except 23503)
// returns the error and the page is retried next pass: a failover (25006), a permission or schema error,
// a connection or timeout must never advance the cursor. A data error retries the page row by row; a row
// PG refuses for its data is skipped (logged at Error, counted in ReconcileSkipped), also when it is the
// only row or every row of the page: one poisoned entry must not hold back every later write (round 4 I1).
func (c *Controller) upsertReconciled(ctx context.Context, sid string, rows []pg.TicketRow) (int, error) {
	if len(rows) == 0 {
		return 0, nil
	}
	err := c.repo.UpsertTicketsSync(ctx, sid, rows)
	if err == nil {
		return len(rows), nil
	}
	if !rowDataError(err) {
		return 0, err
	}
	ok := 0
	var skipped []string
	for _, r := range rows {
		rerr := c.repo.UpsertTicketsSync(ctx, sid, []pg.TicketRow{r})
		switch {
		case rerr == nil:
			ok++
		case rowDataError(rerr):
			skipped = append(skipped, r.CustomerID)
			err = rerr
		default:
			return ok, rerr
		}
	}
	if len(skipped) > 0 {
		c.reconcileSkipped.Add(int64(len(skipped)))
		c.log.Error("ticket reconcile: rows skipped", "session", sid, "cids", skipped, "err", err)
	}
	return ok, nil
}

// ReconcileSkipped counts ticket rows the reconcile skipped because PG refused their data (metric hook).
func (c *Controller) ReconcileSkipped() int64 { return c.reconcileSkipped.Load() }

// rowDataError: PG refused this row's data (22 data exception, 23 integrity except 23503, a missing
// referenced row, which another write may create).
func rowDataError(err error) bool {
	var pe *pgconn.PgError
	if !errors.As(err, &pe) || len(pe.Code) != 5 {
		return false
	}
	return pe.Code[:2] == "22" || (pe.Code[:2] == "23" && pe.Code != "23503")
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
	// joined_at is written on INSERT only: for a row the writer never flushed, the entry's stamp. Such rows
	// also have no client_ip / device_hash (the writer that held them died): §8.2 rules cannot see them.
	return pg.TicketRow{CustomerID: cid, Seq: e.Seq, Status: e.Status, FirstTryAtClock: e.FirstTryAt,
		JoinedAt: at, UpdatedAt: at}, true
}

// kickReconcile starts a pass in the background unless one is running (the tick never waits for it).
func (c *Controller) kickReconcile() {
	if !c.reconcileInFlight.CompareAndSwap(false, true) {
		return
	}
	c.runJob(&c.reconcileInFlight, "ticket reconcile", nil, func(ctx context.Context) error {
		_, err := c.ReconcileTickets(ctx)
		return err
	})
}
