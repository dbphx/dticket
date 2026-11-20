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
const (
	reconcilePage     = 500
	reconcileMaxPages = 40 // ≤ 20 000 entries per pass; the next kick continues
	// reconcileOverlap: at the end of the feed the next pass re-reads the last second. Two scripts in the
	// same ms are ordered by member, not by commit, so one committed after a page may sort before its cursor.
	reconcileOverlap = time.Second
	// reconcileKeep: feed members older than this before the end of a pass are trimmed.
	reconcileKeep = 10 * time.Minute
)

// ReconcileTickets runs one Redis → PG pass and returns the number of rows sent to PG. Only the leader
// writes, only for a live session that is not RECOVERING (then Redis is being rebuilt from PG), and only
// while cfg still names the session (and epoch) the pass started with. A transient PG failure ends the
// pass with the cursor after the last good page; a row PG refuses for good is logged and skipped.
func (c *Controller) ReconcileTickets(ctx context.Context) (int, error) {
	if !c.IsLeader() {
		return 0, nil
	}
	cfg, err := c.store.ReadCfg(ctx)
	if err != nil || !reconcilable(cfg) {
		return 0, err
	}
	sid, epoch := cfg.SessionID, cfg.Epoch
	cur, _, err := c.store.ReconcileCursor(ctx)
	if err != nil {
		return 0, err
	}
	written := 0
	var lastMs int64
	for range reconcileMaxPages {
		page, err := c.store.TouchedPage(ctx, cur, reconcilePage)
		if err != nil {
			return written, err
		}
		if len(page) == 0 {
			if lastMs > 0 { // end of the feed after progress: overlap, trim
				end := store.TouchedCursor{Ms: lastMs - reconcileOverlap.Milliseconds()}
				if err := c.store.SetReconcileCursor(ctx, c.ID(), sid, end); err != nil {
					return written, err
				}
				if err := c.store.TrimTouched(ctx, lastMs-reconcileKeep.Milliseconds()); err != nil {
					c.log.Warn("ticket reconcile: feed trim failed", "err", err)
				}
			}
			return written, nil
		}
		// M3: one pass, one session (a reset between pages seeds another session's feed)
		now, err := c.store.ReadCfg(ctx)
		if err != nil {
			return written, err
		}
		if !reconcilable(now) || now.SessionID != sid || now.Epoch != epoch {
			return written, nil
		}
		cids := make([]string, len(page))
		for i, m := range page {
			cids[i] = m.Cid
		}
		entries, err := c.store.GetEntries(ctx, cids)
		if err != nil {
			return written, err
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
	return written, nil // page budget used: the next kick continues from the cursor
}

func reconcilable(cfg *store.WrCfg) bool {
	return cfg != nil && cfg.SessionID != "" && cfg.State != core.StateRecovering && cfg.State != core.StateOff
}

// upsertReconciled writes one page. A transient failure (connection, timeout, deadlock, shutdown) returns
// the error, so the page is retried next pass. A data error (PG refuses a row for good) would stop the
// cursor forever: the page is retried row by row, refused rows are logged and skipped.
func (c *Controller) upsertReconciled(ctx context.Context, sid string, rows []pg.TicketRow) (int, error) {
	if len(rows) == 0 {
		return 0, nil
	}
	err := c.repo.UpsertTicketsSync(ctx, sid, rows)
	if err == nil {
		return len(rows), nil
	}
	if !permanentPgError(err) {
		return 0, err
	}
	ok := 0
	var skipped []string
	for _, r := range rows {
		err := c.repo.UpsertTicketsSync(ctx, sid, []pg.TicketRow{r})
		switch {
		case err == nil:
			ok++
		case permanentPgError(err):
			skipped = append(skipped, r.CustomerID)
		default:
			return ok, err
		}
	}
	c.log.Error("ticket reconcile: rows skipped", "session", sid, "cids", skipped, "err", err)
	return ok, nil
}

// permanentPgError: PG answered and refused the data (not a connection, resource, shutdown or
// concurrency class: 08, 53, 57, 40, 55).
func permanentPgError(err error) bool {
	var pe *pgconn.PgError
	if !errors.As(err, &pe) || len(pe.Code) < 2 {
		return false
	}
	switch pe.Code[:2] {
	case "08", "53", "57", "40", "55", "58", "XX":
		return false
	}
	return true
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
