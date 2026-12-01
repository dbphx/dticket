//go:build int

package guard

// GUARD_QUEUE_SOURCE=projection (plan services-split Task 14): the guard's PG view of the waiting room comes
// from commerce.wr_queue / wr_revocation, fed by the waiting room's events, never from its tables.

import (
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/redis/go-redis/v9"
	"github.com/stretchr/testify/require"
	"github.com/twmb/franz-go/pkg/kadm"
	"github.com/twmb/franz-go/pkg/kgo"

	"github.com/dticket/backend/internal/contracts/wrredis"
	"github.com/dticket/backend/internal/platform"
	"github.com/dticket/backend/internal/platform/kafkax"
	"github.com/dticket/backend/internal/platform/outboxrelay"
	"github.com/dticket/backend/internal/testkit"
	wradmin "github.com/dticket/backend/internal/wr/admin"
	"github.com/dticket/backend/internal/wr/core"
	wrpg "github.com/dticket/backend/internal/wr/pg"
	wrstore "github.com/dticket/backend/internal/wr/store"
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

// cfgReadCounter counts the gate witness's reads (HMGET <cfg> state sessionId epoch) of one key.
type cfgReadCounter struct {
	key string
	n   atomic.Int64
}

func (h *cfgReadCounter) DialHook(next redis.DialHook) redis.DialHook { return next }
func (h *cfgReadCounter) ProcessHook(next redis.ProcessHook) redis.ProcessHook {
	return func(ctx context.Context, cmd redis.Cmder) error {
		if a := cmd.Args(); len(a) == 5 && strings.EqualFold(fmt.Sprint(a[0]), "hmget") && a[1] == h.key {
			h.n.Add(1)
		}
		return next(ctx, cmd)
	}
}
func (h *cfgReadCounter) ProcessPipelineHook(next redis.ProcessPipelineHook) redis.ProcessPipelineHook {
	return next
}

// Fix round 1 (I1): the projection stalled (relay, queue controller or commerce.wr-projection down: nothing
// reaches commerce.wr_queue) while staff switch an event's gate on. The guard must not fail open: the event
// queue's Redis cfg runs the new session, so the order without an admission is refused, exactly as the wrpg
// source decides; switched off (the controller ends the cfg), it passes again. A projected ENDED session whose
// cfg has not caught up yet is not a gate. The witness reads Redis once per 1 s event → queue cache refill only.
func TestGateWhileProjectionStalled(t *testing.T) {
	e := startEnv(t)
	e.reset(t)
	ev := uuid.NewString()
	show := seedSaleShow(t, e.pool, ev, "proj-stalled")
	ek := core.NewKeys(ev)
	hook := &cfgReadCounter{key: ek.Cfg}
	rdb := redis.NewClient(e.rdb.Options())
	t.Cleanup(func() { _ = rdb.Close() })
	rdb.AddHook(hook)
	stalled, err := NewQueueDirectory(e.pool, QueueSourceProjection, WithGateCfg(rdb, 0, nil)) // nothing projects
	require.NoError(t, err)
	tun := DefaultTuning()
	g := New(Deps{Redis: rdb, Pool: e.pool, Directory: stalled, JwksURL: e.issuer.jwksURL, ApiTaskCount: 1, Tuning: &tun})
	check := func() error { return g.Check(bg, orderFor(show), uuid.NewString()) }
	waitCache := func() { time.Sleep(1100 * time.Millisecond) }

	require.NoError(t, check(), "no gate anywhere: passes")

	// ON: the waiting room's session (its event sits in waitingroom.outbox, unrelayed) and the controller's cfg
	sid := seedEventSession(t, e.pool, ev, "ACTIVE", time.Now().Add(-time.Minute), 1)
	require.NoError(t, e.rdb.Set(bg, ek.Boot, "b", 0).Err())
	require.NoError(t, e.rdb.HSet(bg, ek.Cfg, "state", "ACTIVE", "epoch", "1", "sessionId", sid, "holdRate", "150", "holdBudget", "6").Err())
	waitCache()
	var rows int
	require.NoError(t, e.pool.QueryRow(bg, `SELECT count(*) FROM commerce.wr_queue WHERE queue_id = $1`, ev).Scan(&rows))
	require.Zero(t, rows, "the projection is stalled")
	before := hook.n.Load()
	for range 50 {
		rejects(t, check(), core.ErrAdmissionRequired)
	}
	require.LessOrEqual(t, hook.n.Load()-before, int64(1), "the witness read is cached with the event's gate (1 s), never per request")

	// the projection catches up with an ENDED of that very session while Redis still runs it: not a gate
	_, err = e.pool.Exec(bg, `INSERT INTO commerce.wr_queue (queue_id, session_id, event_id, state, prequeue_at, opens_at, epoch, hold_budget, hold_rate, version)
		VALUES ($1, $2, $3, 'ENDED', now() - interval '1 minute', now(), 1, 6, 150, 9)`, ev, sid, ev)
	require.NoError(t, err)
	waitCache()
	require.NoError(t, check(), "the projection's ENDED of the cfg's own session wins")

	// a new gate (another session) while the projection still holds the old one ENDED: gated again
	sid2 := uuid.NewString()
	require.NoError(t, e.rdb.HSet(bg, ek.Cfg, "state", "PREQUEUE", "epoch", "2", "sessionId", sid2).Err())
	waitCache()
	rejects(t, check(), core.ErrAdmissionRequired)

	// OFF: the controller ends the cfg (state OFF), or the cfg is gone: passes
	require.NoError(t, e.rdb.HSet(bg, ek.Cfg, "state", "OFF").Err())
	waitCache()
	require.NoError(t, check())
	require.NoError(t, e.rdb.Del(bg, ek.Cfg).Err())
	waitCache()
	require.NoError(t, check())

	// Redis down: the projection is the only witness left (no gate there → passes; the state step is not reached)
	dead, err := NewQueueDirectory(e.pool, QueueSourceProjection, WithGateCfg(deadRedis(t), 0, nil))
	require.NoError(t, err)
	s, err := dead.EventQueueSession(bg, ev)
	require.NoError(t, err)
	require.Nil(t, s)
}

// Fix round 2: gate ON while the queue controller is down (crash, restart, rollout): no cfg is ever written and
// the relay (in the controller) does not run, so the projection has nothing either. Gate ON writes the armed
// marker right after its commit: the guard refuses the event's orders without an admission. OFF deletes it (the
// order passes again); a stale marker of a session the projection holds ENDED is ignored. A failed marker write
// answers 503 (never a silent success) and ON again re-arms the same session.
func TestGateArmedWhileControllerDown(t *testing.T) {
	e := startEnv(t)
	e.reset(t)
	ev := uuid.NewString()
	show := seedSaleShow(t, e.pool, ev, "proj-armed")
	_, err := e.pool.Exec(bg, `INSERT INTO waitingroom.event_state (event_id, status, version) VALUES ($1, 'ON_SALE', 1)`, ev)
	require.NoError(t, err)
	ek := core.NewKeys(ev)
	svc := wradmin.New(wradmin.Deps{Repo: wrpg.NewRepo(e.pool), Store: wrstore.New(e.rdb, "main"), Stores: wrstore.NewRegistry(e.rdb)})
	stalled, err := NewQueueDirectory(e.pool, QueueSourceProjection, WithGateCfg(e.rdb, 0, nil)) // nothing projects
	require.NoError(t, err)
	now := time.Now()
	q := newQueueResolver(e.pool, stalled, "main", func() time.Time { return now }, time.Minute, time.Second)
	gated := func() bool {
		now = now.Add(1100 * time.Millisecond) // past the 1 s cache
		tg, err := q.target(bg, orderFor(show))
		require.NoError(t, err)
		return !tg.ungated
	}
	g := New(Deps{Redis: e.rdb, Pool: e.pool, Directory: stalled, JwksURL: e.issuer.jwksURL, ApiTaskCount: 1, Tuning: noCache()})

	require.False(t, gated())
	on, err := svc.GateOn(bg, ev, nil, uuid.NewString())
	require.NoError(t, err)
	require.Zero(t, e.rdb.Exists(bg, ek.Cfg).Val(), "the controller is down: no cfg")
	require.Equal(t, wrredis.ArmedValue(int64(on.Epoch), on.ID), e.rdb.Get(bg, ek.Armed).Val())
	require.True(t, gated(), "armed: the event is gated although nothing else shows the gate")
	require.Error(t, g.Check(bg, orderFor(show), uuid.NewString()), "an order without an admission is refused")

	_, err = svc.GateOff(bg, ev, uuid.NewString())
	require.NoError(t, err)
	require.Zero(t, e.rdb.Exists(bg, ek.Armed).Val(), "OFF clears the marker")
	require.False(t, gated())
	time.Sleep(1100 * time.Millisecond) // the guard's own 1 s event → queue cache
	require.NoError(t, g.Check(bg, orderFor(show), uuid.NewString()), "off: passes")

	// a stale marker (its session ended, its OFF lost) once the projection holds that session ENDED: not a gate
	on2, err := svc.GateOn(bg, ev, nil, uuid.NewString())
	require.NoError(t, err)
	_, err = e.pool.Exec(bg, `UPDATE waiting_room_session SET state = 'ENDED' WHERE id = $1`, on2.ID)
	require.NoError(t, err)
	require.True(t, gated(), "still armed, the projection has nothing")
	_, err = e.pool.Exec(bg, `INSERT INTO commerce.wr_queue (queue_id, session_id, event_id, state, prequeue_at, opens_at, epoch, hold_budget, hold_rate, version)
		VALUES ($1, $2, $3, 'ENDED', now(), now(), $4, 6, 150, 9)`, ev, on2.ID, ev, on2.Epoch)
	require.NoError(t, err)
	require.False(t, gated(), "the projection holds that epoch ENDED: the stale marker is ignored")

	// the marker write fails: 503, the gate is on in PG; ON again (Redis back) answers the same session, armed
	dead := wradmin.New(wradmin.Deps{Repo: wrpg.NewRepo(e.pool), Store: wrstore.New(deadRedis(t), "main"), Stores: wrstore.NewRegistry(deadRedis(t))})
	_, err = dead.GateOn(bg, ev, nil, uuid.NewString())
	var ae *wradmin.Error
	require.ErrorAs(t, err, &ae)
	require.Equal(t, []any{503, "WR_RECOVERING"}, []any{ae.Status, ae.Code})
	require.Equal(t, "GATE_NOT_ARMED", ae.Details.(map[string]any)["reason"])
	again, err := svc.GateOn(bg, ev, nil, uuid.NewString())
	require.NoError(t, err)
	require.Equal(t, ae.Details.(map[string]any)["sessionId"], again.ID)
	require.Equal(t, wrredis.ArmedValue(int64(again.Epoch), again.ID), e.rdb.Get(bg, ek.Armed).Val())
	require.True(t, gated())
}

// countPipelines counts the pipelines a client sends (redis.Hook).
type countPipelines struct{ n atomic.Int32 }

func (c *countPipelines) DialHook(next redis.DialHook) redis.DialHook          { return next }
func (c *countPipelines) ProcessHook(next redis.ProcessHook) redis.ProcessHook { return next }
func (c *countPipelines) ProcessPipelineHook(next redis.ProcessPipelineHook) redis.ProcessPipelineHook {
	return func(ctx context.Context, cmds []redis.Cmder) error { c.n.Add(1); return next(ctx, cmds) }
}

// Final review M5: the gate witness read goes through the guard's shared breaker. Redis down: each failed read
// counts; once the breaker opens, the read is skipped (the projection is the only witness), so a dead Redis
// costs no RedisTimeout per event per second. The answer is the same either way (no projected gate: nil).
func TestGateWitnessUsesBreaker(t *testing.T) {
	e := startEnv(t)
	e.reset(t)
	ev := uuid.NewString()
	rdb := deadRedis(t)
	hook := &countPipelines{}
	rdb.AddHook(hook)
	b := NewBreaker(nil)
	dir, err := NewQueueDirectory(e.pool, QueueSourceProjection, WithGateCfg(rdb, 0, nil), WithBreaker(b))
	require.NoError(t, err)
	for i := 0; i < 5; i++ {
		s, err := dir.EventQueueSession(bg, ev)
		require.NoError(t, err)
		require.Nil(t, s)
	}
	require.EqualValues(t, 5, hook.n.Load(), "each read tried Redis")
	require.True(t, b.IsOpen(), "five down errors open the breaker")
	for i := 0; i < 3; i++ {
		s, err := dir.EventQueueSession(bg, ev)
		require.NoError(t, err)
		require.Nil(t, s)
	}
	require.EqualValues(t, 5, hook.n.Load(), "breaker open: Redis not tried")
}
