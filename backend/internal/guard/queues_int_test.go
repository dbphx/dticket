//go:build int

package guard

// The queue resolver's "event queue scheduled, not open yet" read (GO-API-58): it lives in the same
// event → queue cache as the live read, so it is cached, single-flight and served stale like it.

import (
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/stretchr/testify/require"

	wradmin "github.com/dticket/backend/internal/wr/admin"
	wrpg "github.com/dticket/backend/internal/wr/pg"
	wrstore "github.com/dticket/backend/internal/wr/store"
)

func TestQueueResolverNotOpen(t *testing.T) {
	e := startEnv(t)
	e.reset(t)
	now := time.Now()
	clock := func() time.Time { return now }
	q := newQueueResolver(e.pool, e.dirOf(e.pool), "main", clock, time.Minute, time.Second)
	showID, eventID := uuid.NewString(), uuid.NewString()
	q.shows.put(showID, showEvent{EventID: eventID, Slug: "ev"}, now)
	orderReq := func() *http.Request {
		return httptest.NewRequest(http.MethodPost, "/v1/me/orders", strings.NewReader(`{"showId":"`+showID+`"}`))
	}
	seed := func(state string, pre time.Time) string {
		id := uuid.NewString()
		_, err := e.pool.Exec(bg, `INSERT INTO waiting_room_session (id, queue_id, epoch, state, prequeue_at, opens_at, rate,
			created_by, event_id) VALUES ($1, $2, 1, $3, $4, $5, 70, $6, $7::uuid)`,
			id, eventID, state, pre, pre.Add(15*time.Minute), uuid.NewString(), eventID)
		require.NoError(t, err)
		return id
	}

	// no event queue → ungated (never main), nothing refused
	tg, err := q.target(bg, orderReq())
	require.NoError(t, err)
	require.True(t, tg.ungated)
	require.Equal(t, "", tg.qid)
	require.Nil(t, tg.notOpen)

	// scheduled for later: within the 1 s cache the old answer stands, then the new one
	pre := now.Add(time.Hour).UTC().Truncate(time.Second)
	sid := seed("SCHEDULED", pre)
	tg, _ = q.target(bg, orderReq())
	require.Nil(t, tg.notOpen, "cached ≤ 1 s like every Resolve read")
	now = now.Add(1100 * time.Millisecond)
	tg, err = q.target(bg, orderReq())
	require.NoError(t, err)
	require.NotNil(t, tg.notOpen)
	require.Equal(t, pre, tg.notOpen.PrequeueAt)
	require.Equal(t, pre.Add(15*time.Minute), tg.notOpen.OpensAt)
	require.False(t, tg.ungated)

	// PG down: the last answer is served while ≤ 30 s old, then the read fails (the guard answers INVENTORY_BUSY)
	q.dir = e.dirOf(deadPG(t))
	now = now.Add(2 * time.Second)
	tg, err = q.target(bg, orderReq())
	require.NoError(t, err)
	require.NotNil(t, tg.notOpen, "stale QUEUE_NOT_OPEN, never a silent fallback to main")
	now = now.Add(maxStale + time.Second)
	_, err = q.target(bg, orderReq())
	require.Error(t, err)

	// PG back, the queue goes live (prequeue_at has come) → E's queue as before
	q.dir = e.dirOf(e.pool)
	_, err = e.pool.Exec(bg, `UPDATE waiting_room_session SET prequeue_at = now() - interval '1 minute' WHERE id = $1`, sid)
	require.NoError(t, err)
	now = now.Add(2 * time.Second)
	tg, err = q.target(bg, orderReq())
	require.NoError(t, err)
	require.Equal(t, eventID, tg.qid)
	require.Nil(t, tg.notOpen)
	require.False(t, tg.ungated)

	// ENDED → ungated again (never main)
	_, err = e.pool.Exec(bg, `UPDATE waiting_room_session SET state = 'ENDED' WHERE id = $1`, sid)
	require.NoError(t, err)
	now = now.Add(2 * time.Second)
	tg, err = q.target(bg, orderReq())
	require.NoError(t, err)
	require.True(t, tg.ungated)
	require.Nil(t, tg.notOpen)

	// a body naming no show is not an event's order: main decides (the handler rejects it)
	tg, err = q.target(bg, httptest.NewRequest(http.MethodPost, "/v1/me/orders", strings.NewReader(`{}`)))
	require.NoError(t, err)
	require.Equal(t, "main", tg.qid)
	require.False(t, tg.ungated)
}

// The staff switch (GO-API-74) end to end for the guard: ON gates the event's order, OFF lets it through
// without an admission at once (after the ≤ 1 s cache), ON again gates it again.
func TestQueueResolverFollowsTheGateSwitch(t *testing.T) {
	e := startEnv(t)
	e.reset(t)
	var cat, venue, eventID, showID string
	require.NoError(t, e.pool.QueryRow(bg, `INSERT INTO category (name) VALUES ('Nhạc') RETURNING id::text`).Scan(&cat))
	require.NoError(t, e.pool.QueryRow(bg, `INSERT INTO venue (name, province_code) VALUES ('Nhà hát', '79') RETURNING id::text`).Scan(&venue))
	require.NoError(t, e.pool.QueryRow(bg, `INSERT INTO event (slug, title, category_id, organizer_name, status)
		VALUES ('gate-switch', 'Đêm nhạc', $1, 'BTC', 'ON_SALE') RETURNING id::text`, cat).Scan(&eventID))
	require.NoError(t, e.pool.QueryRow(bg, `INSERT INTO show (event_id, venue_id, starts_at, ends_at)
		VALUES ($1, $2, now() + interval '30 days', now() + interval '30 days 3 hours') RETURNING id::text`, eventID, venue).Scan(&showID))
	// the gate switch reads the waiting room's projection of catalog's event (waitingroom.event_state, Task 14)
	_, err := e.pool.Exec(bg, `INSERT INTO waitingroom.event_state (event_id, status, version) VALUES ($1, 'ON_SALE', 1)`, eventID)
	require.NoError(t, err)
	svc := wradmin.New(wradmin.Deps{Repo: wrpg.NewRepo(e.pool), Store: wrstore.New(e.rdb, "main")})

	now := time.Now()
	q := newQueueResolver(e.pool, e.dirOf(e.pool), "main", func() time.Time { return now }, time.Minute, time.Second)
	q.shows.put(showID, showEvent{EventID: eventID, Slug: "gate-switch"}, now)
	target := func() target {
		now = now.Add(1100 * time.Millisecond) // past the 1 s cache
		tg, err := q.target(bg, httptest.NewRequest(http.MethodPost, "/v1/me/orders", strings.NewReader(`{"showId":"`+showID+`"}`)))
		require.NoError(t, err)
		return tg
	}
	require.True(t, target().ungated, "no gate yet")
	_, err = svc.GateOn(bg, eventID, nil, uuid.NewString())
	require.NoError(t, err)
	tg := target()
	require.False(t, tg.ungated)
	require.Equal(t, eventID, tg.qid)
	_, err = svc.GateOff(bg, eventID, uuid.NewString())
	require.NoError(t, err)
	tg = target()
	require.True(t, tg.ungated, "off: orders pass without an admission")
	require.Equal(t, "", tg.qid)
	_, err = svc.GateOn(bg, eventID, nil, uuid.NewString())
	require.NoError(t, err)
	require.Equal(t, eventID, target().qid)
}

// The show → event lookup reads commerce's sale projection (SALE_STATE_SOURCE=projection, plan services-split
// Task 10): a show only commerce knows resolves to its event and slug; a placeholder event (a command's row
// before its first snapshot) resolves with an empty slug. The rollback (catalog) reads catalog's tables and
// does not know commerce-only rows.
func TestShowToEventFromProjection(t *testing.T) {
	e := startEnv(t)
	e.reset(t)
	eventID, showID, phEvent, phShow := uuid.NewString(), uuid.NewString(), uuid.NewString(), uuid.NewString()
	_, err := e.pool.Exec(bg, `INSERT INTO commerce.sale_event (id, status, title, slug, hold_ttl_seconds,
		max_per_customer_per_show, version) VALUES ($1, 'ON_SALE', 'Đêm nhạc', 'dem-nhac-proj', 600, 10, 1), ($2, NULL, NULL, NULL, NULL, NULL, 0)`,
		eventID, phEvent)
	require.NoError(t, err)
	_, err = e.pool.Exec(bg, `INSERT INTO commerce.sale_show (id, event_id, status, starts_at)
		VALUES ($1, $2, 'SCHEDULED', now() + interval '30 days'), ($3, $4, NULL, NULL)`, showID, eventID, phShow, phEvent)
	require.NoError(t, err)
	order := func(show string) *http.Request {
		return httptest.NewRequest(http.MethodPost, "/v1/me/orders", strings.NewReader(`{"showId":"`+show+`"}`))
	}

	q := newQueueResolver(e.pool, e.dirOf(e.pool), "main", time.Now, time.Minute, time.Second)
	tg, err := q.target(bg, order(showID))
	require.NoError(t, err)
	require.Equal(t, showEvent{EventID: eventID, Slug: "dem-nhac-proj"}, tg.ev)
	require.True(t, tg.ungated, "no queue for the event: never main")
	tg, err = q.target(bg, order(phShow))
	require.NoError(t, err)
	require.Equal(t, showEvent{EventID: phEvent, Slug: ""}, tg.ev)

	c := newQueueResolver(e.pool, e.dirOf(e.pool), "main", time.Now, time.Minute, time.Second).fromCatalog(true)
	tg, err = c.target(bg, order(showID))
	require.NoError(t, err)
	require.Equal(t, "main", tg.qid, "catalog has no such show: the fallback queue")
	require.Equal(t, showEvent{}, tg.ev)
}
