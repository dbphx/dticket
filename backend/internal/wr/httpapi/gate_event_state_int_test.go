//go:build int

package httpapi

// Task 14: an event that leaves the sale for good (CANCELLED, ENDED) has its gate ended by the waiting room
// itself, from catalog.event.state (consumer group waitingroom.event-state → Repo.ApplyEventState), no longer
// in catalog's cancel transaction: state ENDED (the controller ends it in Redis), audited WR_GATE_OFF with the
// reason; idempotent; the gate switch judges the event by the same projection.

import (
	"context"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/stretchr/testify/require"

	"github.com/dticket/backend/internal/wr/pg"
)

func TestEventStateEndsTheGate(t *testing.T) {
	e := startEnv(t)
	e.reset(t)
	a := e.makeApp(t, nil)
	setStatus := func(ev, status string) {
		_, err := e.pool.Exec(bg, `UPDATE event SET status = $2::event_status, state_version = state_version + 1 WHERE id = $1`, ev, status)
		require.NoError(t, err)
		e.projectEvent(t, ev)
	}
	gateOn := func(ev string) string {
		r := a.api("POST", gateBase+"/"+ev+"/on", nil)
		require.Equal(t, 200, r.code, string(r.body))
		return r.json(t)["id"].(string)
	}
	state := func(id string) string {
		var s string
		require.NoError(t, e.pool.QueryRow(bg, `SELECT state FROM waiting_room_session WHERE id = $1`, id).Scan(&s))
		return s
	}
	offAudit := func(ev string) []string {
		rows, err := e.pool.Query(bg, `SELECT details->>'reason' || ' ' || (details->>'sessionId') FROM waitingroom.audit_log
			WHERE action = 'WR_GATE_OFF' AND target = $1 ORDER BY created_at`, ev)
		require.NoError(t, err)
		var out []string
		for rows.Next() {
			var s string
			require.NoError(t, rows.Scan(&s))
			out = append(out, s)
		}
		return out
	}

	t.Run("cancel ends this event's gate only, audited once", func(t *testing.T) {
		ev, other := e.seedGateEvent(t, "ON_SALE", time.Now()), e.seedGateEvent(t, "ON_SALE", time.Now())
		sid, otherSid := gateOn(ev), gateOn(other)
		e.setState(t, sid, "ACTIVE")
		setStatus(ev, "CANCELLED")
		require.Equal(t, "ENDED", state(sid))
		require.Equal(t, "SCHEDULED", state(otherSid), "only this event's gate")
		require.Equal(t, []string{"EVENT_CANCELLED " + sid}, offAudit(ev))
		e.projectEvent(t, ev) // a redelivery: nothing left to end
		require.Equal(t, []string{"EVENT_CANCELLED " + sid}, offAudit(ev))
		r := a.api("POST", gateBase+"/"+ev+"/on", nil)
		require.Equal(t, 409, r.code, string(r.body))
		require.Equal(t, "EVENT_NOT_SELLABLE", r.json(t)["error"].(map[string]any)["code"])
	})

	t.Run("ENDED ends it too; an older state never brings the event back", func(t *testing.T) {
		ev := e.seedGateEvent(t, "ON_SALE", time.Now())
		sid := gateOn(ev)
		setStatus(ev, "ENDED")
		require.Equal(t, "ENDED", state(sid))
		require.Equal(t, []string{"EVENT_ENDED " + sid}, offAudit(ev))
		applied, _, err := e.repo.ApplyEventState(bg, pg.EventStateRow{EventID: ev, Status: "ON_SALE", Version: 1}, uuid.NewString())
		require.NoError(t, err)
		require.False(t, applied, "version guard")
		require.Equal(t, 409, a.api("POST", gateBase+"/"+ev+"/on", nil).code)
	})

	t.Run("an event without a gate is just projected", func(t *testing.T) {
		ev := e.seedGateEvent(t, "ON_SALE", time.Now())
		setStatus(ev, "CANCELLED")
		require.Empty(t, offAudit(ev))
		g, err := e.repo.EventStateOf(bg, ev)
		require.NoError(t, err)
		require.Equal(t, "CANCELLED", g.Status)
	})

	t.Run("a switch ON in flight is waited for, and its session is ended by the cancel that follows", func(t *testing.T) {
		ev := e.seedGateEvent(t, "ON_SALE", time.Now())
		tx, err := e.pool.Begin(bg)
		require.NoError(t, err)
		defer func() { _ = tx.Rollback(bg) }()
		g, err := e.repo.GateEventRow(bg, tx, ev) // the switch's FOR SHARE
		require.NoError(t, err)
		require.Equal(t, "ON_SALE", g.Status)
		_, err = e.pool.Exec(bg, `UPDATE event SET status = 'CANCELLED', state_version = state_version + 1 WHERE id = $1`, ev)
		require.NoError(t, err)
		applied := make(chan error, 1)
		go func() {
			ctx, cancel := context.WithTimeout(bg, 10*time.Second)
			defer cancel()
			etx, err := e.pool.Begin(ctx)
			if err != nil {
				applied <- err
				return
			}
			st, err := buildState(ctx, etx, ev)
			_ = etx.Rollback(ctx)
			if err != nil {
				applied <- err
				return
			}
			_, _, err = e.repo.ApplyEventState(ctx, st, uuid.NewString())
			applied <- err
		}()
		select {
		case err := <-applied:
			t.Fatalf("the apply did not wait for the switch's lock: %v", err)
		case <-time.After(300 * time.Millisecond):
		}
		row, err := e.repo.CreateSession(bg, pg.NewSession{PrequeueAt: g.Now, OpensAt: g.Now, Rate: 70, CreatedBy: uuid.NewString(),
			QueueID: ev, EventID: &ev}, tx)
		require.NoError(t, err)
		require.NoError(t, tx.Commit(bg))
		require.NoError(t, <-applied)
		require.Equal(t, "ENDED", state(row.ID), "the cancel after the switch ended the session it created")
	})

	t.Run("ON right after the event was created: 503 EVENT_STATE_PENDING until its state lands, then 200", func(t *testing.T) {
		var cat, ev string
		require.NoError(t, e.pool.QueryRow(bg, `INSERT INTO category (name) VALUES ('Nhạc '||gen_random_uuid()::text) RETURNING id::text`).Scan(&cat))
		require.NoError(t, e.pool.QueryRow(bg, `INSERT INTO event (slug, title, category_id, organizer_name, status)
			VALUES ('pending-'||left(gen_random_uuid()::text, 8), 'Mới', $1, 'BTC', 'ON_SALE') RETURNING id::text`, cat).Scan(&ev))
		r := a.api("POST", gateBase+"/"+ev+"/on", nil)
		require.Equal(t, 503, r.code, string(r.body))
		require.Equal(t, "EVENT_STATE_PENDING", r.json(t)["error"].(map[string]any)["code"])
		require.Equal(t, "1", r.header.Get("Retry-After"))
		e.projectEvent(t, ev)
		gateOn(ev)
	})
}
