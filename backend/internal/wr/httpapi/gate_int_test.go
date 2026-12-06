//go:build int

package httpapi

// The staff switch of an event's waiting room (GO-API-74): POST /admin/v1/waiting-room/events/{id}/on|off.

import (
	"context"
	"encoding/json"
	"sync"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/stretchr/testify/require"

	"github.com/dticket/backend/internal/catalog"
	"github.com/dticket/backend/internal/wr/adapters"
	"github.com/dticket/backend/internal/wr/pg"

	"github.com/dticket/backend/internal/wr/core"
	"github.com/dticket/backend/internal/wr/store"
)

const gateBase = "/admin/v1/waiting-room/events"

// seedGateEvent: an event with one show and one ticket type whose sale starts at saleStart.
func (e *env) seedGateEvent(t *testing.T, status string, saleStart time.Time) string {
	t.Helper()
	var cat, venue, ev, show string
	require.NoError(t, e.pool.QueryRow(bg, `INSERT INTO category (name) VALUES ('Nhạc '||gen_random_uuid()::text) RETURNING id::text`).Scan(&cat))
	require.NoError(t, e.pool.QueryRow(bg, `INSERT INTO venue (name, province_code) VALUES ('Nhà hát', '79') RETURNING id::text`).Scan(&venue))
	require.NoError(t, e.pool.QueryRow(bg, `INSERT INTO event (slug, title, category_id, organizer_name, status)
      VALUES ('gate-'||left(gen_random_uuid()::text, 8), 'Đêm nhạc', $1, 'BTC', $2::event_status) RETURNING id::text`, cat, status).Scan(&ev))
	require.NoError(t, e.pool.QueryRow(bg, `INSERT INTO show (event_id, venue_id, starts_at, ends_at)
      VALUES ($1, $2, now() + interval '30 days', now() + interval '30 days 3 hours') RETURNING id::text`, ev, venue).Scan(&show))
	for i, off := range []time.Duration{0, 24 * time.Hour} { // the earliest wins
		// catalog's definitions: the gate reads the earliest sale start there (catalog.ticket_type, Task 12)
		_, err := e.pool.Exec(bg, `INSERT INTO catalog.ticket_type (id, show_id, seq_no, code, name, price, mode, initial_capacity, inventory_buckets,
          max_per_order, sale_starts_at, sale_ends_at, status)
        VALUES (gen_random_uuid(), $1, $2::int, 'T'||$2::int::text, 'Vé', 100000, 'GA', 100, 1, 10, $3::timestamptz, $3::timestamptz + interval '10 days', 'ACTIVE')`,
			show, i+1, saleStart.Add(off))
		require.NoError(t, err)
	}
	e.projectEvent(t, ev)
	return ev
}

// projectEvent gives the waiting room catalog's current state of ev the way the consumer group
// waitingroom.event-state does (Task 14): catalog's snapshot (catalog.BuildEventState on catalog's tables) →
// adapters.EventStateRow → Repo.ApplyEventState (version guard; a CANCELLED / ENDED status ends the gate).
func (e *env) projectEvent(t *testing.T, ev string) {
	t.Helper()
	tx, err := e.pool.Begin(bg)
	require.NoError(t, err)
	defer func() { _ = tx.Rollback(bg) }()
	st, err := buildState(bg, tx, ev)
	require.NoError(t, err)
	require.NoError(t, tx.Commit(bg))
	_, _, err = e.repo.ApplyEventState(bg, st, "00000000-0000-0000-0000-000000000000")
	require.NoError(t, err)
}

// buildState is catalog's snapshot of ev (on catalog's tables, in tx) as the gate's projection row.
func buildState(ctx context.Context, tx pgx.Tx, ev string) (pg.EventStateRow, error) {
	if _, err := tx.Exec(ctx, `SET LOCAL search_path = catalog, commerce, public`); err != nil {
		return pg.EventStateRow{}, err
	}
	st, err := catalog.BuildEventState(ctx, tx, ev)
	if err != nil {
		return pg.EventStateRow{}, err
	}
	return adapters.EventStateRow(st), nil
}

func (e *env) gateAudit(t *testing.T, action, ev string) int {
	t.Helper()
	var n int
	require.NoError(t, e.pool.QueryRow(bg, `SELECT count(*) FROM audit_log WHERE action = $1 AND target = $2`, action, ev).Scan(&n))
	return n
}

func (e *env) liveCount(t *testing.T, ev string) int {
	t.Helper()
	var n int
	require.NoError(t, e.pool.QueryRow(bg, `SELECT count(*) FROM waiting_room_session WHERE queue_id = $1 AND state <> 'ENDED'`, ev).Scan(&n))
	return n
}

func parseT(t *testing.T, v any) time.Time {
	t.Helper()
	tm, err := time.Parse(time.RFC3339Nano, v.(string))
	require.NoError(t, err)
	return tm
}

func TestGateOnOff(t *testing.T) {
	e := startEnv(t)
	e.reset(t)
	a := e.makeApp(t, nil)

	t.Run("on creates the event's session: prequeue now, opens at the earliest sale start, never closes", func(t *testing.T) {
		sale := time.Now().Add(2 * time.Hour).UTC().Truncate(time.Millisecond)
		ev := e.seedGateEvent(t, "PUBLISHED", sale)
		r := a.api("POST", gateBase+"/"+ev+"/on", nil)
		require.Equal(t, 200, r.code, string(r.body))
		s := r.json(t)
		require.Equal(t, ev, s["queueId"])
		require.Equal(t, ev, s["eventId"])
		require.Equal(t, "SCHEDULED", s["state"])
		require.Nil(t, s["closesAt"])
		require.WithinDuration(t, sale, parseT(t, s["opensAt"]), time.Millisecond)
		require.WithinDuration(t, time.Now(), parseT(t, s["prequeueAt"]), 5*time.Second)
		require.EqualValues(t, 70, s["rate"]) // the create default
		require.Equal(t, 1, e.gateAudit(t, "WR_GATE_ON", ev))

		// the second on is idempotent: the same session, settings untouched, no second audit row
		r2 := a.api("POST", gateBase+"/"+ev+"/on", map[string]any{"maxActive": 5})
		require.Equal(t, 200, r2.code, string(r2.body))
		require.Equal(t, s["id"], r2.json(t)["id"])
		require.Nil(t, r2.json(t)["maxActive"])
		require.Equal(t, 1, e.liveCount(t, ev))
		require.Equal(t, 1, e.gateAudit(t, "WR_GATE_ON", ev))
	})

	t.Run("opens at once when the sale already started; the settings in the body apply", func(t *testing.T) {
		ev := e.seedGateEvent(t, "ON_SALE", time.Now().Add(-time.Hour))
		r := a.api("POST", gateBase+"/"+ev+"/on", map[string]any{"maxActive": 30, "rate": 20, "burst": 40, "admissionTtlS": 300})
		require.Equal(t, 200, r.code, string(r.body))
		s := r.json(t)
		require.WithinDuration(t, time.Now(), parseT(t, s["opensAt"]), 5*time.Second)
		require.EqualValues(t, 30, s["maxActive"])
		require.EqualValues(t, 20, s["rate"])
		require.EqualValues(t, 40, s["burst"])
		require.EqualValues(t, 300, s["admissionTtlS"])
		// the prequeue is live for the resolver at once (prequeue_at <= PG now())
		qid, live, err := e.repo.ResolveQueue(bg, ev)
		require.NoError(t, err)
		require.True(t, live)
		require.Equal(t, ev, qid)
	})

	t.Run("invalid settings → 400; unknown keys → 400", func(t *testing.T) {
		ev := e.seedGateEvent(t, "ON_SALE", time.Now())
		require.Equal(t, 400, a.api("POST", gateBase+"/"+ev+"/on", map[string]any{"rate": 0}).code)
		require.Equal(t, 400, a.api("POST", gateBase+"/"+ev+"/on", map[string]any{"closesAt": "2030-01-01T00:00:00Z"}).code)
		require.Equal(t, 400, a.api("POST", gateBase+"/"+ev+"/on", map[string]any{"admissionTtlS": 1}).code)
		require.Equal(t, 0, e.liveCount(t, ev))
	})

	t.Run("concurrent ons end in one session", func(t *testing.T) {
		ev := e.seedGateEvent(t, "ON_SALE", time.Now())
		var wg sync.WaitGroup
		ids := make([]string, 12)
		codes := make([]int, 12)
		for i := range ids {
			wg.Go(func() {
				r := a.api("POST", gateBase+"/"+ev+"/on", nil)
				codes[i] = r.code
				var m map[string]any
				_ = json.Unmarshal(r.body, &m)
				ids[i], _ = m["id"].(string)
			})
		}
		wg.Wait()
		for i := range ids {
			require.Equal(t, 200, codes[i])
			require.Equal(t, ids[0], ids[i])
		}
		require.Equal(t, 1, e.liveCount(t, ev))
		var n int
		require.NoError(t, e.pool.QueryRow(bg, `SELECT count(*) FROM waiting_room_session WHERE queue_id = $1`, ev).Scan(&n))
		require.Equal(t, 1, n)
		require.Equal(t, 1, e.gateAudit(t, "WR_GATE_ON", ev))
	})

	t.Run("on needs a sellable event", func(t *testing.T) {
		for _, st := range []string{"DRAFT", "CANCELLED", "ENDED"} {
			ev := e.seedGateEvent(t, st, time.Now())
			r := a.api("POST", gateBase+"/"+ev+"/on", nil)
			require.Equal(t, 409, r.code, st+" "+string(r.body))
			require.Equal(t, "EVENT_NOT_SELLABLE", r.json(t)["error"].(map[string]any)["code"])
			require.Equal(t, 0, e.liveCount(t, ev))
		}
		ev := e.seedGateEvent(t, "SOLD_OUT", time.Now())
		require.Equal(t, 200, a.api("POST", gateBase+"/"+ev+"/on", nil).code)
		// an event the waiting room has no state of yet (just created / published, or unknown): 503
		// EVENT_STATE_PENDING with Retry-After: 1, never a 404 (fix round 1, I2); not an event id at all: 404
		r := a.api("POST", gateBase+"/"+uuid.NewString()+"/on", nil)
		require.Equal(t, 503, r.code, string(r.body))
		require.Equal(t, "EVENT_STATE_PENDING", r.json(t)["error"].(map[string]any)["code"])
		require.Equal(t, "1", r.header.Get("Retry-After"))
		require.Equal(t, 404, a.api("POST", gateBase+"/nope/on", nil).code)
	})

	t.Run("off ends the session; off twice; on, off, on is a new session; every change audited", func(t *testing.T) {
		ev := e.seedGateEvent(t, "ON_SALE", time.Now())
		first := a.api("POST", gateBase+"/"+ev+"/on", nil).json(t)
		off := a.api("POST", gateBase+"/"+ev+"/off", nil)
		require.Equal(t, 200, off.code, string(off.body))
		m := off.json(t)
		require.Equal(t, false, m["on"])
		require.Equal(t, "ENDED", m["session"].(map[string]any)["state"])
		require.Equal(t, first["id"], m["session"].(map[string]any)["id"])
		require.Equal(t, 0, e.liveCount(t, ev))
		_, live, err := e.repo.ResolveQueue(bg, ev)
		require.NoError(t, err)
		require.False(t, live, "the guard now lets orders through without an admission")

		off2 := a.api("POST", gateBase+"/"+ev+"/off", nil)
		require.Equal(t, 200, off2.code, string(off2.body))
		require.Nil(t, off2.json(t)["session"])
		require.Equal(t, 1, e.gateAudit(t, "WR_GATE_OFF", ev))
		var details string
		require.NoError(t, e.pool.QueryRow(bg, `SELECT details::text FROM audit_log WHERE action = 'WR_GATE_OFF' AND target = $1`, ev).Scan(&details))
		require.Contains(t, details, `"reason": "ADMIN_OFF"`)

		second := a.api("POST", gateBase+"/"+ev+"/on", nil)
		require.Equal(t, 200, second.code, string(second.body))
		require.NotEqual(t, first["id"], second.json(t)["id"])
		require.EqualValues(t, 2, second.json(t)["epoch"])
		require.Equal(t, 1, e.liveCount(t, ev))
		require.Equal(t, 2, e.gateAudit(t, "WR_GATE_ON", ev))
		// off on an event that never had a gate
		never := e.seedGateEvent(t, "ON_SALE", time.Now())
		require.Equal(t, 200, a.api("POST", gateBase+"/"+never+"/off", nil).code)
		require.Equal(t, 0, e.gateAudit(t, "WR_GATE_OFF", never))
		require.Equal(t, 503, a.api("POST", gateBase+"/"+uuid.NewString()+"/off", nil).code, "EVENT_STATE_PENDING")
	})

	t.Run("GET: off → on:false; on → the session and the live numbers", func(t *testing.T) {
		ev := e.seedGateEvent(t, "ON_SALE", time.Now())
		r := a.api("GET", gateBase+"/"+ev, nil)
		require.Equal(t, 200, r.code, string(r.body))
		require.Equal(t, map[string]any{"on": false, "session": nil,
			"live": map[string]any{"waiting": float64(0), "activeAdmissions": float64(0), "carried": float64(0), "maxActive": float64(0)}}, r.json(t))
		on := a.api("POST", gateBase+"/"+ev+"/on", nil).json(t)
		m := a.api("GET", gateBase+"/"+ev, nil).json(t)
		require.Equal(t, true, m["on"])
		require.Equal(t, on["id"], m["session"].(map[string]any)["id"])
		require.Contains(t, m["live"], "waiting")
		require.Contains(t, m["live"], "activeAdmissions")
		require.Contains(t, m["live"], "carried")
		require.Contains(t, m["live"], "maxActive")
		// GET shows the event queue's own session and needs no projected event state: an unprojected event is off
		require.Equal(t, false, a.api("GET", gateBase+"/"+uuid.NewString(), nil).json(t)["on"])
		// live numbers of a running session
		e.setState(t, on["id"].(string), "ACTIVE")
		k := core.NewKeys(ev)
		c := defaultCfg()
		c.SessionID, c.State, c.MaxActive = on["id"].(string), core.StateActive, 30_000
		require.NoError(t, e.rdb.HSet(bg, k.Cfg, store.CfgToHash(c)).Err())
		require.NoError(t, e.rdb.Set(bg, k.Ceiling, 60_000, 0).Err())
		require.NoError(t, e.rdb.Set(bg, k.Issued, 50, 0).Err())
		require.NoError(t, e.rdb.Set(bg, k.Serving, 20, 0).Err())
		live := a.api("GET", gateBase+"/"+ev, nil).json(t)["live"].(map[string]any)
		require.EqualValues(t, 30, live["waiting"])
		require.EqualValues(t, 30_000, live["maxActive"])
		// GO-API-136: the status line's health block — calling, then an automatic pause PG has not recorded yet
		h := a.api("GET", gateBase+"/"+ev, nil).json(t)["health"].(map[string]any)
		require.Nil(t, h["hardPause"])
		require.Equal(t, "ok", h["redis"])
		pausedAt := time.Now().UnixMilli()
		require.NoError(t, e.rdb.HSet(bg, k.Cfg, "hardPause", "1", "autoHardPausedAt", pausedAt).Err())
		reason := "PG_UNWRITABLE"
		require.NoError(t, store.New(e.rdb, ev).WriteQueueHealth(bg, store.QueueHealth{AtMs: pausedAt, Pg: "down", PauseReason: &reason}))
		h = a.api("GET", gateBase+"/"+ev, nil).json(t)["health"].(map[string]any)
		require.Equal(t, "down", h["pg"])
		hp := h["hardPause"].(map[string]any)
		require.Equal(t, true, hp["auto"])
		require.Equal(t, "PG_UNWRITABLE", hp["reason"])
		require.Nil(t, h["autoResume"])
	})

	t.Run("staff auth is required", func(t *testing.T) {
		ev := e.seedGateEvent(t, "ON_SALE", time.Now())
		for _, mu := range [][2]string{{"GET", ""}, {"POST", "/on"}, {"POST", "/off"}} {
			require.Equal(t, 401, a.do(mu[0], gateBase+"/"+ev+mu[1], nil, map[string]string{}).code, mu[1])
		}
		require.Equal(t, 0, e.liveCount(t, ev))
	})
}
