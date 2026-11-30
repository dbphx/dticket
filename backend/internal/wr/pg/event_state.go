package pg

// The gate's view of catalog's events (plan services-split Task 14): waitingroom.event_state, applied by the
// consumer group waitingroom.event-state from catalog.event.state (dticket.catalog.event-state.v1). The gate
// switch reads it (GateEventRow) instead of catalog's rows, and an event that becomes CANCELLED or ENDED has its
// live session ended here, in the waiting room, instead of in catalog's cancel transaction.
//
// Staleness: the projection trails catalog by the relay and consumer lag (normally well under a second; longer
// while Kafka or the queue controller is down). In that window the switch judges the event by its previous
// status: ON for an event just cancelled may still create a session (409 EVENT_NOT_SELLABLE otherwise); the
// cancel's state then ends it as soon as it arrives (both lock the event_state row: the apply's FOR UPDATE waits
// for a switch's FOR SHARE and vice versa, so a session the switch creates is never missed by the apply that
// follows it). An event too new to have been projected answers 503 EVENT_STATE_PENDING (Retry-After: 1) until its
// first state lands (it may well exist: never a 404).

import (
	"context"
	"errors"
	"time"

	"github.com/jackc/pgx/v5"
)

// EventStateRow is one catalog.event.state as the gate needs it.
type EventStateRow struct {
	EventID string
	Status  string
	// FirstSaleStart is the earliest sale_starts_at of the ticket types of the event's non-cancelled shows (nil: none).
	FirstSaleStart *time.Time
	Version        int64
}

// GateEndReason is WR_GATE_OFF's reason for an event that left the sale for good.
func GateEndReason(status string) (string, bool) {
	switch status {
	case "CANCELLED":
		return "EVENT_CANCELLED", true
	case "ENDED":
		return "EVENT_ENDED", true
	}
	return "", false
}

// EndedGate is a session the apply ended.
type EndedGate struct {
	SessionID string
	From      string
}

// ApplyEventState applies st in one transaction (version guard: an older or equal version changes nothing) and,
// whenever the projected status is CANCELLED or ENDED, ends the event queue's non-ENDED session (the same PG
// write as the admin OFF: the controller ends it in Redis on its next tick) with a WR_GATE_OFF audit row by
// actor (the reason EVENT_CANCELLED / EVENT_ENDED, the event's version). Idempotent: a replay finds no live
// session. Returns whether the state was newer and the sessions it ended.
func (r *Repo) ApplyEventState(ctx context.Context, st EventStateRow, actor string) (applied bool, ended []EndedGate, err error) {
	err = r.Tx(ctx, func(c Querier) error {
		var n int
		if err := c.QueryRow(ctx, `WITH up AS (
			INSERT INTO event_state AS e (event_id, status, first_sale_start, version, updated_at)
			VALUES ($1, $2, $3, $4, clock_timestamp())
			ON CONFLICT (event_id) DO UPDATE SET status = EXCLUDED.status, first_sale_start = EXCLUDED.first_sale_start,
			  version = EXCLUDED.version, updated_at = EXCLUDED.updated_at
			WHERE e.version < EXCLUDED.version
			RETURNING 1)
			SELECT count(*) FROM up`, st.EventID, st.Status, st.FirstSaleStart, st.Version).Scan(&n); err != nil {
			return err
		}
		applied = n > 0
		// the row lock (taken by the upsert when it wrote; taken here otherwise) orders this against the switch
		var status string
		var version int64
		if err := c.QueryRow(ctx, `SELECT status, version FROM event_state WHERE event_id = $1 FOR UPDATE`, st.EventID).
			Scan(&status, &version); err != nil {
			return err
		}
		reason, terminal := GateEndReason(status)
		if !terminal {
			return nil
		}
		rows, err := c.Query(ctx, `WITH cur AS (
			SELECT id, state FROM waiting_room_session WHERE queue_id = $1 AND state <> 'ENDED' FOR UPDATE)
			UPDATE waiting_room_session s SET state = 'ENDED', updated_at = clock_timestamp()
			  FROM cur WHERE s.id = cur.id RETURNING s.id::text, cur.state`, st.EventID)
		if err != nil {
			return err
		}
		ended, err = pgx.CollectRows(rows, func(row pgx.CollectableRow) (EndedGate, error) {
			var g EndedGate
			return g, row.Scan(&g.SessionID, &g.From)
		})
		if err != nil {
			return err
		}
		for _, g := range ended {
			if err := r.Audit(ctx, actor, "WR_GATE_OFF", st.EventID, map[string]any{"sessionId": g.SessionID, "from": g.From,
				"to": "ENDED", "reason": reason, "eventVersion": version}, c); err != nil {
				return err
			}
		}
		return nil
	})
	if err != nil {
		return false, nil, err
	}
	return applied, ended, nil
}

// EventStateOf returns the projected event (nil: not projected).
func (r *Repo) EventStateOf(ctx context.Context, eventID string) (*EventStateRow, error) {
	var s EventStateRow
	err := r.pool.QueryRow(ctx, `SELECT event_id::text, status, first_sale_start, version FROM event_state WHERE event_id = $1`,
		eventID).Scan(&s.EventID, &s.Status, &s.FirstSaleStart, &s.Version)
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, nil
	}
	return &s, err
}
