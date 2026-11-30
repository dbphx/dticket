//go:build int

package guard

// GUARD_QUEUE_SOURCE=projection (plan services-split Task 14): the guard's PG view of the waiting room comes
// from commerce.wr_queue / wr_revocation, fed by the waiting room's events, never from its tables.

import (
	"context"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/stretchr/testify/require"
	"github.com/twmb/franz-go/pkg/kadm"
	"github.com/twmb/franz-go/pkg/kgo"

	"github.com/dticket/backend/internal/platform"
	"github.com/dticket/backend/internal/platform/kafkax"
	"github.com/dticket/backend/internal/platform/outboxrelay"
	"github.com/dticket/backend/internal/testkit"
	"github.com/dticket/backend/internal/wr/core"
)

// seedSaleShow gives the guard's show → event lookup (commerce's sale projection) one show of event ev.
func seedSaleShow(t *testing.T, pool *pgxpool.Pool, ev, slug string) string {
	t.Helper()
	show := uuid.NewString()
	_, err := pool.Exec(bg, `INSERT INTO commerce.sale_event (id, status, title, slug, hold_ttl_seconds, max_per_customer_per_show, version)
		VALUES ($1, 'ON_SALE', 'Đêm nhạc', $2, 600, 10, 1)`, ev, slug)
	require.NoError(t, err)
	_, err = pool.Exec(bg, `INSERT INTO commerce.sale_show (id, event_id, status, starts_at) VALUES ($1, $2, 'SCHEDULED', now() + interval '30 days')`,
		show, ev)
	require.NoError(t, err)
	return show
}

// seedEventSession inserts event queue ev's session (the waiting room's table; its trigger writes the event).
func seedEventSession(t *testing.T, pool *pgxpool.Pool, ev, state string, pre time.Time, epoch int) string {
	t.Helper()
	id := uuid.NewString()
	_, err := pool.Exec(bg, `INSERT INTO waiting_room_session (id, queue_id, epoch, state, prequeue_at, opens_at, rate, created_by, event_id)
		VALUES ($1, $2, $3, $4, $5, $6, 70, $7, $8::uuid)`, id, ev, epoch, state, pre, pre.Add(15*time.Minute), uuid.NewString(), ev)
	require.NoError(t, err)
	return id
}

func orderFor(show string) *http.Request {
	return httptest.NewRequest(http.MethodPost, "/v1/me/orders", strings.NewReader(`{"showId":"`+show+`"}`))
}

// Every Resolve case of queues_int_test.go, read from the projection: no gate → ungated; scheduled →
// SALES_CLOSED QUEUE_NOT_OPEN; live → the event's queue (no token → ADMISSION_REQUIRED); live in PG while the
// event's Redis cfg says OFF (the go-live / end window) → 503 INVENTORY_BUSY; ENDED → ungated again. The
// waiting room's rows are never read: the guard's directory is the projection, and the projection is fed only
// through the events its triggers write (applied by WRProjection.Handle).
func TestResolveFromProjection(t *testing.T) {
	e := startEnv(t)
	e.source = QueueSourceProjection
	e.reset(t)
	ev := uuid.NewString()
	show := seedSaleShow(t, e.pool, ev, "proj-resolve")
	g := e.guardOf(nil)
	_, isProj := g.queues.dir.(*instantProjection)
	require.True(t, isProj, "the projection directory")
	ek := core.NewKeys(ev)
	check := func() error { return g.Check(bg, orderFor(show), uuid.NewString()) }
	waitCache := func() { time.Sleep(1100 * time.Millisecond) } // the 1 s event → queue cache

	require.NoError(t, check(), "no gate: the order passes without an admission")

	pre := time.Now().Add(time.Hour).UTC().Truncate(time.Second)
	sid := seedEventSession(t, e.pool, ev, "SCHEDULED", pre, 1)
	waitCache()
	we := rejects(t, check(), core.ErrSalesClosed)
	require.Equal(t, "QUEUE_NOT_OPEN", we.Details["reason"])
	require.Equal(t, pre.Format(time.RFC3339), we.Details["prequeueAt"])
	var proj string
	require.NoError(t, e.pool.QueryRow(bg, `SELECT state FROM commerce.wr_queue WHERE queue_id = $1`, ev).Scan(&proj))
	require.Equal(t, "SCHEDULED", proj)

	// live in PG, but E's Redis cfg still says OFF (its controller has not ticked since): never ungated, 503
	require.NoError(t, e.rdb.Set(bg, ek.Boot, "b", 0).Err())
	require.NoError(t, e.rdb.HSet(bg, ek.Cfg, "state", "OFF").Err())
	_, err := e.pool.Exec(bg, `UPDATE waiting_room_session SET state = 'ACTIVE', prequeue_at = now() - interval '1 minute' WHERE id = $1`, sid)
	require.NoError(t, err)
	waitCache()
	rejects(t, check(), core.ErrInventoryBusy)

	// E's Redis cfg live: the order needs E's admission
	require.NoError(t, e.rdb.HSet(bg, ek.Cfg, "state", "ACTIVE", "epoch", "1", "sessionId", sid, "holdRate", "150", "holdBudget", "6").Err())
	we = rejects(t, check(), core.ErrAdmissionRequired)
	require.Contains(t, we.Details["queueUrl"], "event="+ev)

	// ENDED (the waiting room's end; Redis may still say ACTIVE for a tick): ungated again, main never consulted
	_, err = e.pool.Exec(bg, `UPDATE waiting_room_session SET state = 'ENDED' WHERE id = $1`, sid)
	require.NoError(t, err)
	waitCache()
	require.NoError(t, check())
	require.NoError(t, e.pool.QueryRow(bg, `SELECT state FROM commerce.wr_queue WHERE queue_id = $1`, ev).Scan(&proj))
	require.Equal(t, "ENDED", proj)

	// a later session of the queue (higher epoch) replaces the ended one; an event of the old one changes nothing
	sid2 := seedEventSession(t, e.pool, ev, "SCHEDULED", pre, 2)
	_, err = e.pool.Exec(bg, `UPDATE waiting_room_session SET hold_budget = 9 WHERE id = $1`, sid) // the ended session, written late
	require.NoError(t, err)
	waitCache()
	rejects(t, check(), core.ErrSalesClosed)
	var cur string
	require.NoError(t, e.pool.QueryRow(bg, `SELECT session_id::text FROM commerce.wr_queue WHERE queue_id = $1`, ev).Scan(&cur))
	require.Equal(t, sid2, cur)
}

// Redis down: a revoked admission (by jti) and a revoked customer are refused from the projection's revocation
// list; an untouched admission of the same session passes, and the epoch comes from the projected session.
func TestRevocationFallbackFromProjection(t *testing.T) {
	e := startEnv(t)
	e.source = QueueSourceProjection
	e.reset(t)
	sid := e.seedLive(t, liveOpts{epoch: i64(7)})
	ok := e.admit(t, admitOpts{sessionID: sid})
	byCid := e.admit(t, admitOpts{sessionID: sid})
	byJti := e.admit(t, admitOpts{sessionID: sid})
	revokeInPg(t, e, sid, byCid.cid)
	_, err := e.pool.Exec(bg, `UPDATE waiting_room_admission SET revoked_at = now() WHERE jti = $1`, byJti.jti)
	require.NoError(t, err)

	g := e.guardOf(func(d *Deps) { d.Redis = deadRedis(t) })
	require.NoError(t, g.Check(bg, req(ok.token, "header"), ok.cid))
	rejects(t, g.Check(bg, req(byJti.token, "header"), byJti.cid), core.ErrAdmissionInvalid)
	rejects(t, g.Check(bg, req(byCid.token, "header"), byCid.cid), core.ErrAdmissionInvalid)
	var kinds []string
	rows, err := e.pool.Query(bg, `SELECT kind || ':' || subject FROM commerce.wr_revocation WHERE session_id = $1 ORDER BY 1`, sid)
	require.NoError(t, err)
	for rows.Next() {
		var s string
		require.NoError(t, rows.Scan(&s))
		kinds = append(kinds, s)
	}
	require.Equal(t, []string{"admission:" + byJti.jti, "customer:" + byCid.cid}, kinds)
	oldEp := e.issuer.sign(t, claims{Sub: ok.cid, Ep: 6, Jti: ok.jti})
	rejects(t, g.Check(bg, req(oldEp, "header"), ok.cid), core.ErrAdmissionInvalid)

	// a redelivered revocation (the same event again) changes nothing
	require.NoError(t, projectPending(bg, e.pool))
	_, err = e.pool.Exec(bg, `UPDATE waitingroom.outbox SET published_at = NULL`)
	require.NoError(t, err)
	require.NoError(t, projectPending(bg, e.pool))
	var n int
	require.NoError(t, e.pool.QueryRow(bg, `SELECT count(*) FROM commerce.wr_revocation WHERE session_id = $1`, sid).Scan(&n))
	require.Equal(t, 2, n)
}

// The real path, end to end: the waiting room's relay (waitingroom.outbox → Kafka) and commerce's consumer group
// (commerce.wr-projection) — a session's end reaches the projection within 1 s of its commit, and the guard
// answers OFF (ungated) within that plus its 1 s queue cache.
func TestProjectionLagBound(t *testing.T) {
	e := startEnv(t)
	e.reset(t)
	brokers := testkit.StartKafka(t)
	cl, err := kgo.NewClient(kgo.SeedBrokers(brokers))
	require.NoError(t, err)
	require.NoError(t, kafkax.EnsureTopics(bg, kadm.NewClient(cl), "development"))
	cl.Close()
	wurl, err := platform.WithSearchPath(e.pool.Config().ConnString(), "waitingroom")
	require.NoError(t, err)
	wpool, err := platform.NewPGPool(bg, wurl, 4, 5*time.Second)
	require.NoError(t, err)
	t.Cleanup(wpool.Close)
	prod, err := kafkax.NewProducer(kafkax.ProducerConfig{Brokers: []string{brokers}, ClientID: "test"})
	require.NoError(t, err)
	t.Cleanup(prod.Close)
	cons, err := kafkax.NewConsumer((&WRProjection{Pool: e.pool}).Config([]string{brokers}))
	require.NoError(t, err)
	ctx, cancel := context.WithCancel(bg)
	done := make(chan struct{}, 2)
	go func() {
		_ = outboxrelay.New(outboxrelay.Options{Pool: wpool, Producer: prod, Routes: outboxrelay.WaitingRoomRoutes, Schema: "waitingroom"}).Run(ctx)
		done <- struct{}{}
	}()
	go func() { _ = cons.Run(ctx); done <- struct{}{} }()
	t.Cleanup(func() { cancel(); <-done; <-done })

	ev := uuid.NewString()
	show := seedSaleShow(t, e.pool, ev, "proj-lag")
	dir, err := NewQueueDirectory(e.pool, QueueSourceProjection)
	require.NoError(t, err)
	q := newQueueResolver(e.pool, dir, "main", time.Now, time.Minute, DefaultTuning().QueueCache)
	projected := func(state string) bool {
		var s string
		_ = e.pool.QueryRow(bg, `SELECT state FROM commerce.wr_queue WHERE queue_id = $1`, ev).Scan(&s)
		return s == state
	}

	// warm-up (the consumer group joins; not part of the bound): a live gate is seen
	sid := seedEventSession(t, e.pool, ev, "ACTIVE", time.Now().Add(-time.Minute), 1)
	require.Eventually(t, func() bool { return projected("ACTIVE") }, 60*time.Second, 20*time.Millisecond)
	require.Eventually(t, func() bool {
		tg, err := q.target(bg, orderFor(show))
		return err == nil && tg.qid == ev
	}, 5*time.Second, 20*time.Millisecond)

	for i := range 3 {
		if i > 0 { // the gate on again for the next round
			sid = seedEventSession(t, e.pool, ev, "ACTIVE", time.Now().Add(-time.Minute), i+1)
			require.Eventually(t, func() bool {
				tg, err := q.target(bg, orderFor(show))
				return err == nil && tg.qid == ev
			}, 5*time.Second, 20*time.Millisecond)
		}
		_, err = e.pool.Exec(bg, `UPDATE waiting_room_session SET state = 'ENDED' WHERE id = $1`, sid)
		require.NoError(t, err)
		start := time.Now()
		require.Eventually(t, func() bool { return projected("ENDED") }, 5*time.Second, 10*time.Millisecond)
		lag := time.Since(start)
		require.Eventually(t, func() bool {
			tg, err := q.target(bg, orderFor(show))
			return err == nil && tg.ungated
		}, 5*time.Second, 10*time.Millisecond)
		seen := time.Since(start)
		t.Logf("round %d: projected ENDED after %s, guard ungated after %s", i, lag, seen)
		require.LessOrEqual(t, lag, time.Second, "projection lag")
		require.LessOrEqual(t, seen, time.Second+DefaultTuning().QueueCache+100*time.Millisecond, "lag + the 1 s cache")
	}
}
