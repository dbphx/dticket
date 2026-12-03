//go:build int

package httpapi

// Per-event waiting rooms: queue-http serves any queue (`q`), finds an event's queue for /status
// (`event`), and signs tickets and admissions with the queue they belong to.

import (
	"context"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/golang-jwt/jwt/v5"
	"github.com/google/uuid"
	"github.com/stretchr/testify/require"

	"github.com/dticket/backend/internal/wr/core"
	"github.com/dticket/backend/internal/wr/pg"
	"github.com/dticket/backend/internal/wr/store"
)

// seedQueue: a live PG session in qid (prequeue_at given) + its Redis cfg and ceiling. Returns the session id.
func (e *env) seedQueue(t *testing.T, qid string, prequeueAt time.Time) string {
	t.Helper()
	id := uuid.NewString()
	_, err := e.pool.Exec(bg, `INSERT INTO waiting_room_session
       (id, queue_id, epoch, state, prequeue_at, opens_at, closes_at, rate, burst, max_active,
        auto_brake, hard_pause, message_vi, message_en, created_by)
     VALUES ($1,$2,7,'ACTIVE',$3,$4,NULL,70,NULL,NULL,true,false,NULL,NULL,$5)`,
		id, qid, prequeueAt, prequeueAt.Add(15*time.Minute), uuid.NewString())
	require.NoError(t, err)
	k := core.NewKeys(qid)
	c := defaultCfg()
	c.SessionID = id
	require.NoError(t, e.rdb.HSet(bg, k.Cfg, store.CfgToHash(c)).Err())
	require.NoError(t, e.rdb.Set(bg, k.Ceiling, 1_000_000, 0).Err())
	return id
}

func admissionQid(t *testing.T, token string) string {
	t.Helper()
	c := jwt.MapClaims{}
	_, _, err := jwt.NewParser().ParseUnverified(token, c)
	require.NoError(t, err)
	q, _ := c["qid"].(string)
	return q
}

func TestTwoQueuesIndependent(t *testing.T) {
	e := startEnv(t)
	e.seed(t, "")
	ev := uuid.NewString()
	kE := core.NewKeys(ev)
	sidE := e.seedQueue(t, ev, time.Now().Add(-time.Minute))
	a := e.makeApp(t, nil)
	qE := "?q=" + ev

	cid, auth := e.token(t)
	rE := a.do("POST", "/wr/v1/join"+qE, map[string]any{"turnstileToken": "pass"}, authH(auth))
	require.Equal(t, 200, rE.code, string(rE.body))
	require.EqualValues(t, 1, rE.json(t)["seq"])
	ticketE := rE.json(t)["ticket"].(string)
	pE := verifyTicket(t, e, ticketE)
	require.Equal(t, ev, pE.Qid)

	rM := a.join(auth, nil)
	require.Equal(t, 200, rM.code, string(rM.body))
	require.EqualValues(t, 1, rM.json(t)["seq"])
	ticketM := rM.json(t)["ticket"].(string)
	require.Equal(t, "main", verifyTicket(t, e, ticketM).Qid)

	// each queue holds its own entry
	enE, err := store.New(e.rdb, ev).GetEntry(bg, cid)
	require.NoError(t, err)
	require.NotNil(t, enE)
	require.NotNil(t, e.entry(t, cid))

	t.Run("E's ticket is invalid on main", func(t *testing.T) {
		e.setServing(t, 1)
		r := a.redeem(auth, map[string]any{"ticket": ticketE})
		require.Equal(t, 400, r.code, string(r.body))
		require.Equal(t, "WR_TICKET_INVALID", r.errCode(t))
	})

	t.Run("redeem on E: the admission carries qid E; main's carries main", func(t *testing.T) {
		require.NoError(t, e.rdb.Set(bg, kE.Serving, 1, 0).Err())
		r := a.do("POST", "/wr/v1/redeem"+qE, map[string]any{"ticket": ticketE}, authH(auth))
		require.Equal(t, 200, r.code, string(r.body))
		require.Equal(t, ev, admissionQid(t, r.json(t)["admission"].(string)))
		rows := e.admissionRows(t, cid)
		require.Len(t, rows, 1)
		require.Equal(t, sidE, rows[0].sessionID)

		e.setServing(t, 1)
		r = a.redeem(auth, map[string]any{"ticket": ticketM})
		require.Equal(t, 200, r.code, string(r.body))
		require.Equal(t, "main", admissionQid(t, r.json(t)["admission"].(string)))
	})

	t.Run("me on main never answers from E", func(t *testing.T) {
		cid2, auth2 := e.token(t)
		r := a.do("POST", "/wr/v1/join"+qE, map[string]any{"turnstileToken": "pass"}, authH(auth2))
		require.Equal(t, 200, r.code, string(r.body))
		tk := r.json(t)["ticket"].(string)
		r = a.me(auth2, "x-queue-ticket", tk)
		require.Equal(t, 404, r.code, string(r.body))
		require.Equal(t, "WR_TICKET_EXPIRED", r.errCode(t))
		r = a.do("GET", "/wr/v1/me"+qE, nil, authH(auth2, "x-queue-ticket", tk))
		require.Equal(t, 200, r.code, string(r.body))
		require.Equal(t, ev, verifyTicket(t, e, r.json(t)["ticket"].(string)).Qid)
		_ = cid2
	})

	t.Run("another queue's cookie ticket does not block a valid header ticket (restore on E)", func(t *testing.T) {
		cid3, auth3 := e.token(t)
		e.upsertTicket(t, sidE, cid3, 42)
		tkE := e.ticketFor(t, cid3, i64(42), ticketOver{qid: ev})
		tkMain := e.ticketFor(t, cid3, i64(7), ticketOver{})
		r := a.do("GET", "/wr/v1/me"+qE, nil, authH(auth3, "x-queue-ticket", tkE, "cookie", "dt_wrt="+tkMain))
		require.Equal(t, 200, r.code, string(r.body))
		require.EqualValues(t, 42, r.json(t)["seq"])
		restored, err := store.New(e.rdb, ev).GetEntry(bg, cid3)
		require.NoError(t, err)
		require.NotNil(t, restored)
		require.EqualValues(t, 42, *restored.Seq)
		require.Nil(t, e.entry(t, cid3), "main untouched")
	})

	t.Run("leave on E leaves main alone", func(t *testing.T) {
		cid4, auth4 := e.token(t)
		require.Equal(t, 200, a.do("POST", "/wr/v1/join"+qE, map[string]any{"turnstileToken": "pass"}, authH(auth4)).code)
		require.Equal(t, 200, a.join(auth4, nil).code)
		r := a.do("DELETE", "/wr/v1/me"+qE, nil, authH(auth4))
		require.Equal(t, 204, r.code, string(r.body))
		en, err := store.New(e.rdb, ev).GetEntry(bg, cid4)
		require.NoError(t, err)
		require.Equal(t, core.EntryAbandoned, en.Status)
		require.NotEqual(t, core.EntryAbandoned, e.entry(t, cid4).Status)
	})
}

func TestStatusByEvent(t *testing.T) {
	e := startEnv(t)

	t.Run("no live queue: the event's own OFF body (qid = the event)", func(t *testing.T) {
		e.reset(t)
		a := e.makeApp(t, nil)
		ev := uuid.NewString()
		r := a.do("GET", "/wr/v1/status?event="+ev, nil, nil)
		require.Equal(t, 200, r.code, string(r.body))
		require.Equal(t, StatusCacheControl, r.header.Get("Cache-Control"))
		m := r.json(t)
		require.Equal(t, "OFF", m["state"])
		require.Equal(t, ev, m["qid"], "never main's qid: the page must not enter main's queue")
		require.Nil(t, m["opensAt"])
	})

	// an event is gated only by its own waiting room: with E's gate off the answer is OFF (the waiting page
	// sends the buyer straight to the checkout), whatever main's state
	t.Run("no session of its own: OFF even when main is live", func(t *testing.T) {
		e.reset(t)
		e.seedQueue(t, "main", time.Now().Add(-time.Minute))
		require.NoError(t, e.rdb.Set(bg, e.k.Status, `{"v":1,"qid":"main","state":"ACTIVE"}`, 0).Err())
		a := e.makeApp(t, nil)
		ev := uuid.NewString()
		r := a.do("GET", "/wr/v1/status?event="+ev, nil, nil)
		require.Equal(t, 200, r.code, string(r.body))
		require.Equal(t, StatusCacheControl, r.header.Get("Cache-Control"))
		m := r.json(t)
		require.Equal(t, "OFF", m["state"])
		require.Equal(t, ev, m["qid"])
		require.Nil(t, m["opensAt"], "no opensAt: the page goes straight to the checkout")
		// not counted in main's status-origin metric
		sec := time.Now().Unix()
		for _, k := range []int64{sec - 1, sec, sec + 1} {
			require.Empty(t, e.rdb.HGet(bg, e.k.Stats(k), "statusOrigin").Val())
		}
		// main itself still answers its own status
		r = a.do("GET", "/wr/v1/status", nil, nil)
		require.Equal(t, `{"v":1,"qid":"main","state":"ACTIVE"}`, string(r.body))
	})

	t.Run("the event's live queue serves its own status", func(t *testing.T) {
		e.reset(t)
		ev := uuid.NewString()
		e.seedQueue(t, ev, time.Now().Add(-time.Minute))
		body := `{"v":1,"qid":"` + ev + `","state":"ACTIVE"}`
		require.NoError(t, e.rdb.Set(bg, core.NewKeys(ev).Status, body, 0).Err())
		a := e.makeApp(t, nil)
		r := a.do("GET", "/wr/v1/status?event="+ev, nil, nil)
		require.Equal(t, 200, r.code, string(r.body))
		require.Equal(t, body, string(r.body))
		require.Equal(t, StatusCacheControl, r.header.Get("Cache-Control"))
		// any other spelling of the same query is refused, never cached (the edge key ignores name case)
		for _, raw := range []string{"event=" + strings.ToUpper(ev), "EVENT=" + ev, "%65vent=" + ev, "Q=" + ev} {
			r = a.do("GET", "/wr/v1/status?"+raw, nil, nil)
			require.Equal(t, 400, r.code, raw+" "+string(r.body))
			require.Equal(t, "WR_QUEUE_INVALID", r.errCode(t))
			require.Equal(t, "no-store", r.header.Get("Cache-Control"), raw)
		}
		// q=E serves the same queue
		r = a.do("GET", "/wr/v1/status?q="+ev, nil, nil)
		require.Equal(t, 200, r.code, string(r.body))
		require.Equal(t, body, string(r.body))
	})

	// GO-API-58: the guard refuses E's orders (SALES_CLOSED QUEUE_NOT_OPEN) until E's queue opens, whatever
	// main's state, so the waiting page must see E's own (scheduled) status, never main's: main's admission
	// would not buy E.
	t.Run("event queue before its prequeue: its own scheduled status, even with main live", func(t *testing.T) {
		e.reset(t)
		ev := uuid.NewString()
		e.seedQueue(t, ev, time.Now().Add(time.Hour))
		evBody := `{"v":1,"qid":"` + ev + `","state":"OFF","opensAt":"2026-12-01T19:15:00+07:00"}`
		require.NoError(t, e.rdb.Set(bg, core.NewKeys(ev).Status, evBody, 0).Err())
		e.seedQueue(t, "main", time.Now().Add(-time.Minute))
		require.NoError(t, e.rdb.Set(bg, e.k.Status, `{"v":1,"qid":"main","state":"ACTIVE"}`, 0).Err())
		a := e.makeApp(t, nil)
		r := a.do("GET", "/wr/v1/status?event="+ev, nil, nil)
		require.Equal(t, 200, r.code, string(r.body))
		require.Equal(t, evBody, string(r.body))
		// q=E answers the same
		r = a.do("GET", "/wr/v1/status?q="+ev, nil, nil)
		require.Equal(t, evBody, string(r.body))
	})

	t.Run("event queue ENDED: OFF, never main's status", func(t *testing.T) {
		e.reset(t)
		ev := uuid.NewString()
		sid := e.seedQueue(t, ev, time.Now().Add(time.Hour))
		_, err := e.pool.Exec(bg, `UPDATE waiting_room_session SET state = 'ENDED' WHERE id = $1`, sid)
		require.NoError(t, err)
		e.seedQueue(t, "main", time.Now().Add(-time.Minute))
		require.NoError(t, e.rdb.Set(bg, e.k.Status, `{"v":1,"qid":"main","state":"ACTIVE"}`, 0).Err())
		a := e.makeApp(t, nil)
		r := a.do("GET", "/wr/v1/status?event="+ev, nil, nil)
		require.Equal(t, 200, r.code, string(r.body))
		require.Equal(t, "OFF", r.json(t)["state"])
	})

	t.Run("resolve is cached for up to 1 s per event", func(t *testing.T) {
		e.reset(t)
		ev := uuid.NewString()
		a := e.makeApp(t, nil)
		r := a.do("GET", "/wr/v1/status?event="+ev, nil, nil)
		require.Equal(t, "OFF", r.json(t)["state"])
		e.seedQueue(t, ev, time.Now().Add(-time.Minute))
		body := `{"v":1,"qid":"` + ev + `","state":"ACTIVE"}`
		require.NoError(t, e.rdb.Set(bg, core.NewKeys(ev).Status, body, 0).Err())
		r = a.do("GET", "/wr/v1/status?event="+ev, nil, nil)
		require.Equal(t, "OFF", r.json(t)["state"], "still cached")
		time.Sleep(1100 * time.Millisecond)
		r = a.do("GET", "/wr/v1/status?event="+ev, nil, nil)
		require.Equal(t, body, string(r.body))
	})
}

func TestQueueInvalid(t *testing.T) {
	e := startEnv(t)
	e.seed(t, "")
	a := e.makeApp(t, nil)
	_, auth := e.token(t)
	bad := []string{"q=bad", "q=MAIN", "q=", "q=" + strings.ToUpper(uuid.NewString()), "q=wr:main:cfg"}
	routes := []struct{ method, path string }{
		{"GET", "/wr/v1/status"}, {"POST", "/wr/v1/join"}, {"POST", "/wr/v1/redeem"},
		{"GET", "/wr/v1/me"}, {"DELETE", "/wr/v1/me"},
	}
	for _, q := range bad {
		for _, rt := range routes {
			var body any
			if rt.method == "POST" {
				body = map[string]any{"turnstileToken": "pass"}
			}
			r := a.do(rt.method, rt.path+"?"+q, body, authH(auth))
			require.Equal(t, 400, r.code, rt.method+" "+rt.path+"?"+q+" "+string(r.body))
			require.Equal(t, "WR_QUEUE_INVALID", r.errCode(t))
		}
	}
	for _, q := range []string{"event=nope", "event=main", "event=&x=1", "event=" + uuid.NewString() + "&q=main",
		"%71=main", "q=%6dain", "Q=main", "q=main&x=1", "x=1", "event=" + uuid.NewString() + "&x=1"} {
		r := a.do("GET", "/wr/v1/status?"+q, nil, nil)
		require.Equal(t, 400, r.code, q+" "+string(r.body))
		require.Equal(t, "WR_QUEUE_INVALID", r.errCode(t))
	}
	keys, err := e.rdb.Keys(bg, "*").Result()
	require.NoError(t, err)
	for _, k := range keys {
		require.True(t, strings.HasPrefix(k, "wr:main:"), k)
	}
}

func TestFailoverEventReachesEveryLiveQueue(t *testing.T) {
	e := startEnv(t)
	e.seed(t, "")
	ev := uuid.NewString()
	e.seedQueue(t, ev, time.Now().Add(time.Hour)) // live, not yet in prequeue: still gets the event
	a := e.makeApp(t, nil)
	r := a.do("POST", "/internal/redis-events", map[string]any{"type": "FAILOVER"}, map[string]string{"x-internal-token": "itok"})
	require.Equal(t, 202, r.code, string(r.body))
	for _, q := range []string{"main", ev} {
		got, err := store.New(e.rdb, q).TakeFailoverEvent(bg)
		require.NoError(t, err)
		require.NotNil(t, got, q)
		require.Equal(t, "FAILOVER", got.Type)
	}
}

// countRepo counts the PG reads the status/queue routes may issue.
type countRepo struct {
	Repo
	snapshots, sessions atomic.Int32
}

func (r *countRepo) LiveQueueSessions(ctx context.Context) ([]pg.LiveQueue, error) {
	r.snapshots.Add(1)
	return r.Repo.LiveQueueSessions(ctx)
}

func (r *countRepo) LiveSession(ctx context.Context, qid string) (*pg.SessionRow, error) {
	r.sessions.Add(1)
	return r.Repo.LiveSession(ctx, qid)
}

// A flood of random queue / event ids costs no bundle, no store, no Redis key and no PG query per request.
func TestUnknownQueueFlood(t *testing.T) {
	e := startEnv(t)
	e.seed(t, "")
	require.NoError(t, e.rdb.Set(bg, e.k.Status, `{"v":1,"qid":"main","state":"ACTIVE"}`, 0).Err())
	cr := &countRepo{}
	a := e.makeApp(t, func(d *Deps) { cr.Repo = d.Repo; d.Repo = cr })
	_, auth := e.token(t)
	start := time.Now()
	var ids []string
	for range 100 {
		id := uuid.NewString()
		ids = append(ids, id)
		r := a.do("GET", "/wr/v1/status?q="+id, nil, nil)
		require.Equal(t, 200, r.code, string(r.body))
		require.Equal(t, "OFF", r.json(t)["state"])
		require.Equal(t, "main", r.json(t)["qid"])
		r = a.do("GET", "/wr/v1/status?event="+id, nil, nil)
		require.Equal(t, 200, r.code, string(r.body))
		require.Equal(t, "OFF", r.json(t)["state"], "an event without its own session is not gated, main live or not")
		require.Equal(t, id, r.json(t)["qid"])
		r = a.do("POST", "/wr/v1/join?q="+id, map[string]any{"turnstileToken": "pass"}, authH(auth))
		require.Equal(t, 409, r.code, string(r.body))
		require.Equal(t, "WR_OFF", r.errCode(t))
		r = a.do("GET", "/wr/v1/me?q="+id, nil, authH(auth))
		require.Equal(t, "WR_OFF", r.errCode(t))
		r = a.do("GET", "/wr/v1/.well-known/jwks.json?q="+id, nil, nil)
		require.Equal(t, 200, r.code)
	}
	secs := int32(time.Since(start)/time.Second) + 1
	require.Equal(t, 1, a.srv.queues.bundles(), "main only")
	require.LessOrEqual(t, cr.snapshots.Load(), secs+1, "snapshot at most once a second")
	require.LessOrEqual(t, cr.sessions.Load(), secs+1, "main's own 1 s session cache only")
	keys, err := e.rdb.Keys(bg, "*").Result()
	require.NoError(t, err)
	for _, k := range keys {
		require.True(t, strings.HasPrefix(k, "wr:main:"), k)
	}
}

func TestEndedQueueBundleDropped(t *testing.T) {
	e := startEnv(t)
	e.seed(t, "")
	ev := uuid.NewString()
	sidE := e.seedQueue(t, ev, time.Now().Add(-time.Minute))
	body := `{"v":1,"qid":"` + ev + `","state":"ACTIVE"}`
	require.NoError(t, e.rdb.Set(bg, core.NewKeys(ev).Status, body, 0).Err())
	a := e.makeApp(t, nil)
	r := a.do("GET", "/wr/v1/status?q="+ev, nil, nil)
	require.Equal(t, body, string(r.body))
	require.Equal(t, 2, a.srv.queues.bundles())

	_, err := e.pool.Exec(bg, `UPDATE waiting_room_session SET state = 'ENDED' WHERE id = $1`, sidE)
	require.NoError(t, err)
	time.Sleep(1100 * time.Millisecond)
	r = a.do("GET", "/wr/v1/status?q="+ev, nil, nil)
	require.Equal(t, 200, r.code, string(r.body))
	require.Equal(t, "OFF", r.json(t)["state"])
	require.Equal(t, 1, a.srv.queues.bundles(), "the ended queue's bundle is dropped; main kept")
	_, auth := e.token(t)
	r = a.do("POST", "/wr/v1/join?q="+ev, map[string]any{"turnstileToken": "pass"}, authH(auth))
	require.Equal(t, "WR_OFF", r.errCode(t))
	require.Equal(t, 1, a.srv.queues.bundles())
}

// GO-API-124 F5 (stress R6): a queue that went live after queue-http's last snapshot answered a false 409
// WR_OFF to its first joins (6–11 per new queue in the stress run). A queue id absent from the snapshot whose
// Redis cfg says it is live makes queue-http refresh the snapshot (coalesced) before answering.
func TestNewQueueFirstSecondNoFalseOff(t *testing.T) {
	e := startEnv(t)
	e.seed(t, "")
	cr := &countRepo{}
	a := e.makeApp(t, func(d *Deps) { cr.Repo = d.Repo; d.Repo = cr })
	_, auth := e.token(t)
	// a snapshot is loaded (no event queue yet)
	r := a.do("POST", "/wr/v1/join?q="+uuid.NewString(), map[string]any{"turnstileToken": "pass"}, authH(auth))
	require.Equal(t, "WR_OFF", r.errCode(t))
	before := cr.snapshots.Load()

	ev := uuid.NewString()
	e.seedQueue(t, ev, time.Now().Add(-time.Second)) // goes live now: PG session + its cfg
	for range 5 {
		_, auth := e.token(t)
		r = a.do("POST", "/wr/v1/join?q="+ev, map[string]any{"turnstileToken": "pass"}, authH(auth))
		require.Equal(t, 200, r.code, string(r.body))
	}
	require.LessOrEqual(t, cr.snapshots.Load()-before, int32(1), "one refresh for the new queue, not one per request")
}

// Review round 1 (minor): a queue whose Redis cfg still says live while PG no longer lists it (ended, the
// controller not caught up yet) forces at most one fresh lookup a second, not one per request.
func TestLiveCfgMissingFromPGIsLookedUpOnceASecond(t *testing.T) {
	e := startEnv(t)
	e.seed(t, "")
	cr := &countRepo{}
	a := e.makeApp(t, func(d *Deps) { cr.Repo = d.Repo; d.Repo = cr })
	ev := uuid.NewString()
	sid := e.seedQueue(t, ev, time.Now().Add(-time.Minute))
	_, err := e.pool.Exec(bg, `UPDATE waiting_room_session SET state = 'ENDED' WHERE id = $1`, sid)
	require.NoError(t, err)
	_, auth := e.token(t)
	before := cr.snapshots.Load()
	start := time.Now()
	for range 50 {
		r := a.do("POST", "/wr/v1/join?q="+ev, map[string]any{"turnstileToken": "pass"}, authH(auth))
		require.Equal(t, "WR_OFF", r.errCode(t))
	}
	secs := int32(time.Since(start)/time.Second) + 1
	require.LessOrEqual(t, cr.snapshots.Load()-before, 2*secs, "%d lookups in %d s", cr.snapshots.Load()-before, secs)
}
