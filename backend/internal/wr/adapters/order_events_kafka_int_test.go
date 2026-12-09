//go:build int

package adapters_test

// WR_ORDER_EVENTS=kafka end to end (plan services-split Task 13): commerce.outbox → the relay →
// dticket.commerce.order.v1 → the waitingroom.orders consumer (KafkaOrderSource) → the controller's OrderSink
// (Redis `active` + PG released_at, the carried projection).

import (
	"context"
	"encoding/json"
	"errors"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/redis/go-redis/v9"
	"github.com/stretchr/testify/require"
	"github.com/twmb/franz-go/pkg/kadm"
	"github.com/twmb/franz-go/pkg/kgo"

	"github.com/dticket/backend/internal/outbox"
	"github.com/dticket/backend/internal/platform"
	"github.com/dticket/backend/internal/platform/kafkax"
	"github.com/dticket/backend/internal/platform/outboxrelay"
	"github.com/dticket/backend/internal/testkit"
	"github.com/dticket/backend/internal/wr/adapters"
	"github.com/dticket/backend/internal/wr/controller"
	"github.com/dticket/backend/internal/wr/core"
	"github.com/dticket/backend/internal/wr/pg"
	"github.com/dticket/backend/internal/wr/store"
)

var bg = context.Background()

var admitSeq atomic.Int64

type kenv struct {
	pool    *pgxpool.Pool // the owner (public first): the waiting room's tables
	cpool   *pgxpool.Pool // the owner on commerce's search_path: commerce.outbox (the relay, the test's writes)
	rdb     *redis.Client
	repo    *pg.Repo
	brokers string
}

// startKafkaEnv: PG, Redis and Kafka (topics created), commerce's relay and the waitingroom.orders consumer
// with the controller's OrderSink (warmed up), until the test ends.
func startKafkaEnv(t *testing.T) *kenv {
	t.Helper()
	e := startKafkaInfra(t)
	e.consume(t, 0)
	e.warmUp(t)
	return e
}

// consume starts a waitingroom.orders consumer (Lookback lb; 0 = the default) and returns its stop.
func (e *kenv) consume(t *testing.T, lb time.Duration) (stop func()) {
	t.Helper()
	sink := controller.NewOrderSink(controller.OrderSinkDeps{Stores: store.NewRegistry(e.rdb), Repo: e.repo})
	cfg := (&adapters.KafkaOrderSource{Sink: sink, Lookback: lb}).Config([]string{e.brokers})
	cfg.Backoff = []time.Duration{10 * time.Millisecond, 10 * time.Millisecond, 10 * time.Millisecond, 10 * time.Millisecond}
	cons, err := kafkax.NewConsumer(cfg)
	require.NoError(t, err)
	ctx, cancel := context.WithCancel(bg)
	done := make(chan struct{})
	go func() { _ = cons.Run(ctx); close(done) }()
	var once sync.Once
	stop = func() { once.Do(func() { cancel(); <-done }) }
	t.Cleanup(stop)
	return stop
}

// startKafkaInfra: PG, Redis, Kafka with the topics, and commerce's relay; no consumer.
func startKafkaInfra(t *testing.T) *kenv {
	t.Helper()
	t.Parallel()
	var base, rurl, brokers string
	var wg sync.WaitGroup
	wg.Add(3)
	go func() { defer wg.Done(); base = testkit.StartPG(t) }()
	go func() { defer wg.Done(); rurl = testkit.StartRedis(t) }()
	go func() { defer wg.Done(); brokers = testkit.StartKafka(t) }()
	wg.Wait()
	if t.Failed() {
		t.FailNow()
	}
	cl, err := kgo.NewClient(kgo.SeedBrokers(brokers))
	require.NoError(t, err)
	require.NoError(t, kafkax.EnsureTopics(bg, kadm.NewClient(cl), "development"))
	cl.Close()
	newPool := func(url string) *pgxpool.Pool {
		p, err := platform.NewPGPool(bg, url, 10, 5*time.Second)
		require.NoError(t, err)
		t.Cleanup(p.Close)
		return p
	}
	curl, err := platform.WithSearchPath(base, "commerce")
	require.NoError(t, err)
	e := &kenv{pool: newPool(testkit.WaitingRoomURL(t, base)), cpool: newPool(curl), brokers: brokers}
	e.rdb, err = platform.NewRedis(rurl, platform.RedisTuning{})
	require.NoError(t, err)
	t.Cleanup(func() { _ = e.rdb.Close() })
	e.repo = pg.NewRepo(e.pool)

	prod, err := kafkax.NewProducer(kafkax.ProducerConfig{Brokers: []string{brokers}, ClientID: "test"})
	require.NoError(t, err)
	t.Cleanup(prod.Close)
	e.run(t, outboxrelay.New(outboxrelay.Options{Pool: e.cpool, Producer: prod, Routes: outboxrelay.CommerceRoutes,
		Schema: "commerce", Holder: "test-relay"}).Run)
	return e
}

// warmUp waits until the relay and the consumer handled one record (the group join, the first fetch): the
// timed assertions measure the steady state, not the container's start-up under a loaded machine.
func (e *kenv) warmUp(t *testing.T) {
	t.Helper()
	oid := uuid.NewString()
	require.NoError(t, pgx.BeginFunc(bg, e.cpool, func(tx pgx.Tx) error {
		return outbox.Add(bg, tx, "order", oid, "order.cancelled", map[string]any{"orderId": oid})
	}))
	require.Eventually(t, func() bool {
		var n int
		_ = e.pool.QueryRow(bg, `SELECT count(*) FROM waitingroom.carried_order WHERE order_id = $1`, oid).Scan(&n)
		return n == 1
	}, 60*time.Second, 50*time.Millisecond, "the waitingroom.orders consumer is running")
}

func (e *kenv) run(t *testing.T, f func(context.Context) error) {
	ctx, cancel := context.WithCancel(bg)
	done := make(chan struct{})
	go func() { _ = f(ctx); close(done) }()
	t.Cleanup(func() { cancel(); <-done })
}

// session creates an ACTIVE session of qid ("main" or an event id).
func (e *kenv) session(t *testing.T, qid string) string {
	t.Helper()
	ns := pg.NewSession{PrequeueAt: time.Now().Add(-time.Hour), OpensAt: time.Now().Add(-time.Minute), Rate: 5,
		CreatedBy: uuid.NewString(), QueueID: qid}
	if qid != core.MainQid {
		ns.EventID = &qid
	}
	row, err := e.repo.CreateSession(bg, ns, nil)
	require.NoError(t, err)
	_, err = e.pool.Exec(bg, `UPDATE waiting_room_session SET state = 'ACTIVE' WHERE id = $1`, row.ID)
	require.NoError(t, err)
	return row.ID
}

// admit: a live admission of cid in qid's session (redeemed redeemedAgo before now), in PG and in qid's `active`.
func (e *kenv) admit(t *testing.T, qid, sid, cid string, redeemedAgo time.Duration) string {
	t.Helper()
	k := core.NewKeys(qid)
	jti := uuid.NewString()
	exp := time.Now().UnixMilli() + 600_000
	seq := admitSeq.Add(1)
	require.NoError(t, e.repo.InsertAdmission(bg, pg.AdmissionRow{JTI: jti, SessionID: sid, CustomerID: cid, Seq: seq, KID: "k",
		Token: "jwt", RedeemedAt: time.Now().Add(-redeemedAgo), ExpiresAt: time.UnixMilli(exp)}))
	tok := "jwt"
	require.NoError(t, e.rdb.HSet(bg, k.Entry(cid), store.EntryToHash(store.Entry{Seq: &seq, Status: core.EntryAdmitted,
		Jti: &jti, AdmExp: &exp, AdmJwt: &tok})).Err())
	require.NoError(t, e.rdb.ZAdd(bg, k.Active, redis.Z{Score: float64(exp), Member: jti}).Err())
	return jti
}

func (e *kenv) inActive(t *testing.T, qid, jti string) bool {
	t.Helper()
	_, err := e.rdb.ZScore(bg, core.NewKeys(qid).Active, jti).Result()
	if errors.Is(err, redis.Nil) {
		return false
	}
	require.NoError(t, err)
	return true
}

func (e *kenv) released(t *testing.T, jti string) bool {
	t.Helper()
	var at *time.Time
	require.NoError(t, e.pool.QueryRow(bg, `SELECT released_at FROM waiting_room_admission WHERE jti = $1`, jti).Scan(&at))
	return at != nil
}

// freed: jti left qid's `active` and is released in PG.
func (e *kenv) freed(t *testing.T, qid, jti string) bool { return !e.inActive(t, qid, jti) && e.released(t, jti) }

// paid writes order.paid in commerce.outbox (as payments does; jti "" = none) and returns the order id.
func (e *kenv) paid(t *testing.T, cid, jti string) string {
	t.Helper()
	oid := uuid.NewString()
	require.NoError(t, pgx.BeginFunc(bg, e.cpool, func(tx pgx.Tx) error { return addPaid(tx, oid, cid, jti) }))
	return oid
}

func addPaid(tx pgx.Tx, oid, cid, jti string) error {
	p := map[string]any{"orderId": oid, "customerId": cid}
	if jti != "" {
		p["admissionJti"] = jti
	}
	return outbox.Add(bg, tx, "order", oid, "order.paid", p)
}

// The release-after-payment budget (e2e: 3 s) with Kafka in the loop.
const releaseWithin = 3 * time.Second

// A buyer holding admissions in two event queues (E, F) pays an E order: only E's admission is freed (the
// order's admissionJti), F keeps the buyer's place.
func TestKafkaPaidReleasesExactJti(t *testing.T) {
	e := startKafkaEnv(t)
	E, F := uuid.NewString(), uuid.NewString()
	eSid, fSid := e.session(t, E), e.session(t, F)
	buyer := uuid.NewString()
	ej, fj := e.admit(t, E, eSid, buyer, 2*time.Minute), e.admit(t, F, fSid, buyer, 2*time.Minute)

	start := time.Now()
	e.paid(t, buyer, ej)
	require.Eventually(t, func() bool { return e.freed(t, E, ej) }, releaseWithin, 20*time.Millisecond)
	t.Logf("released %v after the commit", time.Since(start).Round(time.Millisecond))
	// a later order of the same partition has been handled too, so the E record is fully behind us
	sentinel := uuid.NewString()
	sj := e.admit(t, E, eSid, sentinel, 2*time.Minute)
	e.paid(t, sentinel, sj)
	require.Eventually(t, func() bool { return e.freed(t, E, sj) }, releaseWithin, 20*time.Millisecond)
	require.True(t, e.inActive(t, F, fj), "F keeps the buyer's place")
	require.False(t, e.released(t, fj))
}

// order.paid without an admissionJti (no waiting room at checkout): the customer's admission in `main` is freed,
// never one of an event queue (an event is gated only by its own queue).
func TestKafkaPaidWithoutJtiMainOnly(t *testing.T) {
	e := startKafkaEnv(t)
	E := uuid.NewString()
	mSid, eSid := e.session(t, core.MainQid), e.session(t, E)
	buyer := uuid.NewString()
	mj, ej := e.admit(t, core.MainQid, mSid, buyer, 2*time.Minute), e.admit(t, E, eSid, buyer, 2*time.Minute)

	e.paid(t, buyer, "")
	require.Eventually(t, func() bool { return e.freed(t, core.MainQid, mj) }, releaseWithin, 20*time.Millisecond)
	require.True(t, e.inActive(t, E, ej))
	require.False(t, e.released(t, ej))
}

// A redelivered order.paid (the same record again: a consumer crash before its commit, a DLQ replay) changes
// nothing: the freed admission stays freed, and an admission the buyer redeemed after the payment is not touched.
func TestDuplicatePaidIdempotent(t *testing.T) {
	e := startKafkaEnv(t)
	mSid := e.session(t, core.MainQid)
	buyer := uuid.NewString()
	first := e.admit(t, core.MainQid, mSid, buyer, 2*time.Minute)
	oid := e.paid(t, buyer, "")
	require.Eventually(t, func() bool { return e.freed(t, core.MainQid, first) }, releaseWithin, 20*time.Millisecond)

	// the buyer comes back through the queue after paying (redeemed after the payment)
	time.Sleep(50 * time.Millisecond)
	second := e.admit(t, core.MainQid, mSid, buyer, -time.Second)
	// the very same outbox row published again (same dt-event-id, same dt-occurred-at)
	var id string
	require.NoError(t, e.cpool.QueryRow(bg, `SELECT id::text FROM outbox WHERE key = $1`, oid).Scan(&id))
	_, err := e.cpool.Exec(bg, `UPDATE outbox SET published_at = NULL, topic = NULL WHERE id = $1`, id)
	require.NoError(t, err)
	require.Eventually(t, func() bool {
		var done bool
		_ = e.cpool.QueryRow(bg, `SELECT published_at IS NOT NULL FROM outbox WHERE id = $1`, id).Scan(&done)
		return done
	}, 10*time.Second, 20*time.Millisecond, "republished")
	// a sentinel on the same consumer proves the duplicate was handled
	sentinel := uuid.NewString()
	sj := e.admit(t, core.MainQid, mSid, sentinel, 2*time.Minute)
	e.paid(t, sentinel, "")
	require.Eventually(t, func() bool { return e.freed(t, core.MainQid, sj) }, 10*time.Second, 20*time.Millisecond)
	require.True(t, e.freed(t, core.MainQid, first))
	require.True(t, e.inActive(t, core.MainQid, second), "redeemed after the payment: not this order's admission")
	require.False(t, e.released(t, second))
}

// The hazard the removed commerce.outbox poll covered with a 30 s overlap re-read: an order.paid whose transaction began first but
// commits after later rows were already consumed. The relay publishes it when it commits, so it is released.
func TestLateCommittedOrderStillReleases(t *testing.T) {
	e := startKafkaEnv(t)
	mSid := e.session(t, core.MainQid)
	late, early := uuid.NewString(), uuid.NewString()
	lj := e.admit(t, core.MainQid, mSid, late, 2*time.Minute)
	ej := e.admit(t, core.MainQid, mSid, early, 2*time.Minute)

	tx, err := e.cpool.Begin(bg)
	require.NoError(t, err)
	defer func() { _ = tx.Rollback(bg) }()
	require.NoError(t, addPaid(tx, uuid.NewString(), late, "")) // older created_at and seq, not committed yet
	e.paid(t, early, "")
	require.Eventually(t, func() bool { return e.freed(t, core.MainQid, ej) }, releaseWithin, 20*time.Millisecond)
	time.Sleep(time.Second) // several relay batches and consumer polls run past it
	require.True(t, e.inActive(t, core.MainQid, lj))
	require.NoError(t, tx.Commit(bg))
	require.Eventually(t, func() bool { return e.freed(t, core.MainQid, lj) }, releaseWithin, 20*time.Millisecond)
}

// order.created → the carried projection (PENDING_PAYMENT with event, jti, hold expiry); order.paid ends it.
func TestKafkaCarriedProjection(t *testing.T) {
	e := startKafkaEnv(t)
	ev, oid, jti := uuid.NewString(), uuid.NewString(), uuid.NewString()
	exp := time.Now().Add(10 * time.Minute).UTC().Truncate(time.Microsecond)
	require.NoError(t, pgx.BeginFunc(bg, e.cpool, func(tx pgx.Tx) error {
		return outbox.Add(bg, tx, "order", oid, "order.created", map[string]any{"orderId": oid, "customerId": uuid.NewString(),
			"showId": uuid.NewString(), "channel": "web", "total": "100", "eventId": ev, "admissionJti": jti,
			"holdExpiresAt": exp.Format(time.RFC3339Nano)})
	}))
	status := func() string {
		var s string
		if err := e.pool.QueryRow(bg, `SELECT status FROM waitingroom.carried_order WHERE order_id = $1`, oid).Scan(&s); err != nil {
			return ""
		}
		return s
	}
	require.Eventually(t, func() bool { return status() == pg.CarriedPending }, 5*time.Second, 20*time.Millisecond)
	var gotEv, gotJti string
	var gotExp time.Time
	require.NoError(t, e.pool.QueryRow(bg, `SELECT event_id::text, admission_jti::text, expires_at FROM waitingroom.carried_order
	  WHERE order_id = $1`, oid).Scan(&gotEv, &gotJti, &gotExp))
	require.Equal(t, []string{ev, jti}, []string{gotEv, gotJti})
	require.True(t, exp.Equal(gotExp), "%v vs %v", exp, gotExp)
	require.NoError(t, pgx.BeginFunc(bg, e.cpool, func(tx pgx.Tx) error {
		return outbox.Add(bg, tx, "order", oid, "order.paid", map[string]any{"orderId": oid, "customerId": uuid.NewString(), "eventId": ev})
	}))
	require.Eventually(t, func() bool { return status() == "PAID" }, 5*time.Second, 20*time.Millisecond)
}

// produceAt writes an order record as the relay would, stamped at ts (CreateTime; dt-occurred-at = ts).
func (e *kenv) produceAt(t *testing.T, ts time.Time, typ, oid string, payload any) {
	t.Helper()
	b, err := json.Marshal(payload)
	require.NoError(t, err)
	cl, err := kgo.NewClient(kgo.SeedBrokers(e.brokers))
	require.NoError(t, err)
	defer cl.Close()
	r := &kgo.Record{Topic: adapters.TopicOrder, Key: []byte(oid), Value: b, Timestamp: ts, Headers: []kgo.RecordHeader{
		{Key: kafkax.HeaderEventID, Value: []byte(uuid.Must(uuid.NewV7()).String())},
		{Key: kafkax.HeaderEventType, Value: []byte(typ)},
		{Key: kafkax.HeaderOccurredAt, Value: []byte(ts.UTC().Format("2006-01-02T15:04:05.000Z07:00"))}}}
	require.NoError(t, cl.ProduceSync(bg, r).FirstErr())
}

// A first start (no committed offsets) reads only the last Lookback of the topic (WR_ORDER_EVENTS_LOOKBACK):
// an order.paid of two hours ago is skipped, the recent records are applied (an order.paid, and the
// order.created of a hold still live, so the carried projection has it); a restart resumes from the committed
// offsets, whatever its Lookback (a longer one does not bring the old record back).
func TestKafkaFirstStartLookback(t *testing.T) {
	e := startKafkaInfra(t)
	mSid := e.session(t, core.MainQid)
	oldBuyer, newBuyer := uuid.NewString(), uuid.NewString()
	oj := e.admit(t, core.MainQid, mSid, oldBuyer, 3*time.Hour)
	nj := e.admit(t, core.MainQid, mSid, newBuyer, 10*time.Minute)
	now := time.Now()
	oldOrder, liveOrder, newOrder, ev := uuid.NewString(), uuid.NewString(), uuid.NewString(), uuid.NewString()
	// keyed like newOrder: the same partition, so the first run commits an offset past the old record there (a
	// partition with no record inside the lookback commits nothing, and the restart's 3 h lookback would then read
	// it: that depended on where the random keys landed, a flake)
	e.produceAt(t, now.Add(-2*time.Hour), "order.paid", newOrder, map[string]any{"orderId": oldOrder, "customerId": oldBuyer})
	e.produceAt(t, now.Add(-5*time.Minute), "order.created", liveOrder, map[string]any{"orderId": liveOrder, "customerId": uuid.NewString(),
		"eventId": ev, "holdExpiresAt": now.Add(5 * time.Minute).UTC().Format(time.RFC3339Nano)})
	e.produceAt(t, now.Add(-5*time.Minute), "order.paid", newOrder, map[string]any{"orderId": newOrder, "customerId": newBuyer})

	stop := e.consume(t, 30*time.Minute)
	require.Eventually(t, func() bool { return e.freed(t, core.MainQid, nj) }, 30*time.Second, 20*time.Millisecond, "recent order.paid applied")
	require.Eventually(t, func() bool {
		rows, err := e.repo.CarriedOrders(bg, ev, uuid.NewString())
		return err == nil && len(rows) == 1 && rows[0].OrderID == liveOrder
	}, 10*time.Second, 20*time.Millisecond, "the live hold's order.created is in the carried projection")
	require.True(t, e.inActive(t, core.MainQid, oj), "the order.paid older than the lookback was not read")
	require.False(t, e.released(t, oj))
	var tomb int
	require.NoError(t, e.pool.QueryRow(bg, `SELECT count(*) FROM waitingroom.carried_order WHERE order_id = $1`, oldOrder).Scan(&tomb))
	require.Zero(t, tomb)
	stop()

	// restart with a lookback that would include the old record: committed offsets win
	sentinel := uuid.NewString()
	sj := e.admit(t, core.MainQid, mSid, sentinel, 10*time.Minute)
	e.produceAt(t, time.Now(), "order.paid", uuid.NewString(), map[string]any{"orderId": uuid.NewString(), "customerId": sentinel})
	e.consume(t, 3*time.Hour)
	require.Eventually(t, func() bool { return e.freed(t, core.MainQid, sj) }, 30*time.Second, 20*time.Millisecond)
	require.True(t, e.inActive(t, core.MainQid, oj), "resumed from the committed offsets: the old record stays skipped")
	require.False(t, e.released(t, oj))
}
