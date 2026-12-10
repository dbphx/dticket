//go:build int

package outboxrelay_test

import (
	"context"
	"crypto/rand"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"github.com/twmb/franz-go/pkg/kadm"
	"github.com/twmb/franz-go/pkg/kgo"

	"github.com/dticket/backend/internal/outbox"
	"github.com/dticket/backend/internal/platform/kafkax"
	"github.com/dticket/backend/internal/platform/outboxrelay"
	"github.com/dticket/backend/internal/testkit"
)

type env struct {
	pool    *pgxpool.Pool
	brokers string
}

func newEnv(t *testing.T) env {
	t.Helper()
	t.Parallel()
	ctx := context.Background()
	var url, brokers string
	var wg sync.WaitGroup
	wg.Add(2)
	go func() { defer wg.Done(); url = testkit.StartPG(t) }()
	go func() { defer wg.Done(); brokers = testkit.StartKafka(t) }()
	wg.Wait()
	if t.Failed() {
		t.FailNow()
	}
	pool, err := pgxpool.New(ctx, url)
	require.NoError(t, err)
	t.Cleanup(pool.Close)
	cl, err := kgo.NewClient(kgo.SeedBrokers(brokers))
	require.NoError(t, err)
	defer cl.Close()
	require.NoError(t, kafkax.EnsureTopics(ctx, kadm.NewClient(cl), "development"))
	return env{pool: pool, brokers: brokers}
}

// relay starts a relay (holder) and returns it and its stop (which waits for Run to return).
func (e env) relay(t *testing.T, holder string, setup func(*outboxrelay.Relay)) (*outboxrelay.Relay, func()) {
	t.Helper()
	p, err := kafkax.NewProducer(kafkax.ProducerConfig{Brokers: []string{e.brokers}, ClientID: holder})
	require.NoError(t, err)
	r := outboxrelay.New(outboxrelay.Options{Pool: e.pool, Producer: p, Routes: outboxrelay.CommerceRoutes,
		Schema: "public", Holder: holder})
	if setup != nil {
		setup(r)
	}
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() { _ = r.Run(ctx); close(done) }()
	var once sync.Once
	stop := func() { once.Do(func() { cancel(); <-done; p.Close() }) }
	t.Cleanup(stop)
	return r, stop
}

// add writes one outbox row in its own transaction and returns its id.
func (e env) add(t *testing.T, key, typ string, payload any) string {
	t.Helper()
	var id string
	require.NoError(t, pgx.BeginFunc(context.Background(), e.pool, func(tx pgx.Tx) (err error) {
		id, err = outbox.AddID(context.Background(), tx, "order", key, typ, payload)
		return err
	}))
	return id
}

type rec struct {
	Key     string
	Value   map[string]any
	Headers map[string]string
}

// reader consumes topic from the start.
type reader struct {
	cl  *kgo.Client
	got []rec
}

func (e env) reader(t *testing.T, topic string) *reader {
	t.Helper()
	cl, err := kgo.NewClient(kgo.SeedBrokers(e.brokers), kgo.ConsumeTopics(topic),
		kgo.ConsumeResetOffset(kgo.NewOffset().AtStart()))
	require.NoError(t, err)
	t.Cleanup(cl.Close)
	return &reader{cl: cl}
}

// until polls until done(records so far) or timeout, and returns the records.
func (r *reader) until(t *testing.T, timeout time.Duration, done func([]rec) bool) []rec {
	t.Helper()
	deadline := time.Now().Add(timeout)
	for !done(r.got) {
		if time.Now().After(deadline) {
			t.Fatalf("timeout after %v with %d records", timeout, len(r.got))
		}
		ctx, cancel := context.WithTimeout(context.Background(), 500*time.Millisecond)
		fs := r.cl.PollFetches(ctx)
		cancel()
		fs.EachRecord(func(k *kgo.Record) {
			x := rec{Key: string(k.Key), Headers: map[string]string{}}
			_ = json.Unmarshal(k.Value, &x.Value)
			for _, h := range k.Headers {
				x.Headers[h.Key] = string(h.Value)
			}
			r.got = append(r.got, x)
		})
	}
	return r.got
}

func withKey(rs []rec, key string) []rec {
	var out []rec
	for _, r := range rs {
		if r.Key == key {
			out = append(out, r)
		}
	}
	return out
}

func withEventID(rs []rec, id string) []rec {
	var out []rec
	for _, r := range rs {
		if r.Headers[kafkax.HeaderEventID] == id {
			out = append(out, r)
		}
	}
	return out
}

// newOrder inserts a customer, an event with one show and a PENDING_PAYMENT order; returns the order id.
func newOrder(t *testing.T, pool *pgxpool.Pool) string {
	t.Helper()
	var id string
	require.NoError(t, pool.QueryRow(context.Background(), `WITH cu AS (INSERT INTO identity.customer (email) VALUES ('relay@b.vn') RETURNING id),
	  c AS (INSERT INTO category (name) VALUES ('c') RETURNING id),
	  v AS (INSERT INTO venue (name, province_code) VALUES ('v','79') RETURNING id),
	  e AS (INSERT INTO event (slug, title, category_id, organizer_name) SELECT 'ev-relay','Event relay',c.id,'org' FROM c RETURNING id),
	  s AS (INSERT INTO show (event_id, venue_id, starts_at, ends_at) SELECT e.id, v.id, now()+interval '1 day', now()+interval '2 day' FROM e, v RETURNING id, event_id)
	  INSERT INTO orders (code, customer_id, event_id, show_id, subtotal_amount, total_amount, pricing_snapshot)
	  SELECT 'DT261130REL001', cu.id, s.event_id, s.id, 1, 1, '{}' FROM s, cu RETURNING id::text`).Scan(&id))
	return id
}

// Two transactions on the same orders row, the second one started first: the row lock serializes them, the
// outbox insert follows the lock, so seq order = commit order, and the Kafka order of the key is the commit
// order, round after round, with the relay running all along.
func TestRelayPublishesInSeqOrderPerKey(t *testing.T) {
	e := newEnv(t)
	ctx := context.Background()
	orderID := newOrder(t, e.pool)
	e.relay(t, "r1", nil)
	rd := e.reader(t, outboxrelay.TopicOrder)

	lock := func(tx pgx.Tx) error {
		_, err := tx.Exec(ctx, `SELECT id FROM orders WHERE id = $1 FOR UPDATE`, orderID)
		return err
	}
	var commitOrder []int
	var mu sync.Mutex
	committed := func(n int) { mu.Lock(); commitOrder = append(commitOrder, n); mu.Unlock() }
	const rounds = 10
	for i := 0; i < rounds; i++ {
		late, err := e.pool.Begin(ctx) // begins first, commits second
		require.NoError(t, err)
		_, err = late.Exec(ctx, `SELECT 1`) // its transaction is under way before the first one's
		require.NoError(t, err)
		first, err := e.pool.Begin(ctx)
		require.NoError(t, err)
		require.NoError(t, lock(first))
		var wg sync.WaitGroup
		wg.Add(1)
		go func(n int) {
			defer wg.Done()
			if !assert.NoError(t, lock(late)) { // waits for first's commit
				return
			}
			assert.NoError(t, outbox.Add(ctx, late, "order", orderID, "order.paid", map[string]any{"orderId": orderID, "n": n}))
			assert.NoError(t, late.Commit(ctx))
			committed(n)
		}(2*i + 1)
		time.Sleep(30 * time.Millisecond) // late is queued on the row lock
		require.NoError(t, outbox.Add(ctx, first, "order", orderID, "order.paid", map[string]any{"orderId": orderID, "n": 2 * i}))
		require.NoError(t, first.Commit(ctx))
		committed(2 * i)
		wg.Wait()
	}
	got := withKey(rd.until(t, 30*time.Second, func(rs []rec) bool { return len(withKey(rs, orderID)) >= 2*rounds }), orderID)
	var kafkaOrder []int
	for _, r := range got {
		kafkaOrder = append(kafkaOrder, int(r.Value["n"].(float64)))
	}
	require.Equal(t, commitOrder, kafkaOrder)

	rows, err := e.pool.Query(ctx, `SELECT (payload->>'n')::int FROM outbox WHERE key = $1 ORDER BY seq`, orderID)
	require.NoError(t, err)
	seqOrder, err := pgx.CollectRows(rows, pgx.RowTo[int])
	require.NoError(t, err)
	require.Equal(t, commitOrder, seqOrder, "seq order = commit order")
}

// tx A takes the lower seq and commits only after tx B (higher seq) has been published: A is still published.
func TestRelayLateCommitNotSkipped(t *testing.T) {
	e := newEnv(t)
	ctx := context.Background()
	e.relay(t, "r1", nil)
	rd := e.reader(t, outboxrelay.TopicOrder)

	a, err := e.pool.Begin(ctx)
	require.NoError(t, err)
	defer func() { _ = a.Rollback(ctx) }()
	aID, err := outbox.AddID(ctx, a, "order", "late-a", "order.paid", map[string]any{"orderId": "late-a"})
	require.NoError(t, err)
	bID := e.add(t, "late-b", "order.paid", map[string]any{"orderId": "late-b"})
	var aSeq, bSeq int64
	require.NoError(t, a.QueryRow(ctx, `SELECT seq FROM outbox WHERE id = $1`, aID).Scan(&aSeq))
	require.NoError(t, e.pool.QueryRow(ctx, `SELECT seq FROM outbox WHERE id = $1`, bID).Scan(&bSeq))
	require.Less(t, aSeq, bSeq)

	rd.until(t, 20*time.Second, func(rs []rec) bool { return len(withEventID(rs, bID)) > 0 })
	require.Eventually(t, func() bool {
		var done bool
		_ = e.pool.QueryRow(ctx, `SELECT published_at IS NOT NULL FROM outbox WHERE id = $1`, bID).Scan(&done)
		return done
	}, 5*time.Second, 50*time.Millisecond, "B marked")
	time.Sleep(500 * time.Millisecond) // several relay batches run past seq A
	require.NoError(t, a.Commit(ctx))

	got := rd.until(t, 20*time.Second, func(rs []rec) bool { return len(withEventID(rs, aID)) > 0 })
	require.Len(t, withEventID(got, aID), 1)
	require.Equal(t, "late-a", withEventID(got, aID)[0].Key)
	require.Eventually(t, func() bool {
		var done bool
		_ = e.pool.QueryRow(ctx, `SELECT published_at IS NOT NULL FROM outbox WHERE id = $1`, aID).Scan(&done)
		return done
	}, 5*time.Second, 50*time.Millisecond, "A marked")
}

// A crash after produce, before the mark: the next batch produces the record again with the same
// dt-event-id; published_at is set once, by the batch that got to the mark.
func TestRelayCrashBeforeMarkRepublishes(t *testing.T) {
	e := newEnv(t)
	ctx := context.Background()
	var crashes atomic.Int32
	e.relay(t, "r1", func(r *outboxrelay.Relay) {
		r.SetAfterProduce(func() error {
			if crashes.Add(1) == 1 {
				return errors.New("killed after produce")
			}
			return nil
		})
	})
	rd := e.reader(t, outboxrelay.TopicOrder)
	id := e.add(t, "crash-1", "order.paid", map[string]any{"orderId": "crash-1"})

	got := rd.until(t, 30*time.Second, func(rs []rec) bool { return len(withEventID(rs, id)) >= 2 })
	dup := withEventID(got, id)
	require.Len(t, dup, 2, "published twice")
	require.Equal(t, dup[0].Headers, dup[1].Headers, "same dt-event-id and envelope")
	var at1 time.Time
	require.Eventually(t, func() bool {
		return e.pool.QueryRow(ctx, `SELECT published_at FROM outbox WHERE id = $1 AND published_at IS NOT NULL`, id).Scan(&at1) == nil
	}, 5*time.Second, 50*time.Millisecond)
	time.Sleep(time.Second)
	var at2 time.Time
	var topic string
	require.NoError(t, e.pool.QueryRow(ctx, `SELECT published_at, topic FROM outbox WHERE id = $1`, id).Scan(&at2, &topic))
	require.Equal(t, at1, at2, "published_at set once")
	require.Equal(t, outboxrelay.TopicOrder, topic)
	require.Len(t, withEventID(rd.until(t, time.Second, func([]rec) bool { return true }), id), 2, "no third copy")
}

// Two relays, one lease: only the leader publishes (each record once). The leader dies without giving the
// lease back: the other takes over within 13 s (lease 10 s + its next attempt).
func TestRelaySingleLeader(t *testing.T) {
	e := newEnv(t)
	keep := func(r *outboxrelay.Relay) { r.KeepLeaseOnExit() }
	a, stopA := e.relay(t, "relay-a", keep)
	b, stopB := e.relay(t, "relay-b", keep)
	rd := e.reader(t, outboxrelay.TopicOrder)
	ids := map[string]bool{}
	for i := 0; i < 20; i++ {
		ids[e.add(t, "lead", "order.paid", map[string]any{"orderId": "lead", "n": i})] = true
	}
	got := rd.until(t, 30*time.Second, func(rs []rec) bool { return len(rs) >= 20 })
	time.Sleep(time.Second)
	got = rd.until(t, time.Second, func([]rec) bool { return true })
	require.Len(t, got, 20, "each record once")
	for _, r := range got {
		require.True(t, ids[r.Headers[kafkax.HeaderEventID]])
	}
	require.ElementsMatch(t, []int64{0, 20}, []int64{a.Published(), b.Published()}, "one relay publishes")

	leader, follower, stopLeader := a, b, stopA
	if b.Published() == 20 {
		leader, follower, stopLeader = b, a, stopB
	}
	stopLeader() // killed: the lease stays until it runs out
	start := time.Now()
	id := e.add(t, "lead", "order.paid", map[string]any{"orderId": "lead", "n": 20})
	rd.until(t, 20*time.Second, func(rs []rec) bool { return len(withEventID(rs, id)) > 0 })
	took := time.Since(start)
	require.Less(t, took, 13*time.Second, "takeover")
	require.Eventually(t, func() bool { return follower.Published() == 1 }, 5*time.Second, 20*time.Millisecond, "the follower took over")
	require.EqualValues(t, 20, leader.Published())
	t.Logf("takeover after %v", took)
}

// An unrouted type (inventory.hold.created) is marked published with topic NULL and never sent; the routed
// row after it is published.
func TestUnroutedTypesDropped(t *testing.T) {
	e := newEnv(t)
	ctx := context.Background()
	e.relay(t, "r1", nil)
	rd := e.reader(t, outboxrelay.TopicOrder)
	hold := e.add(t, "drop-1", "inventory.hold.created", map[string]any{"orderId": "drop-1"})
	paid := e.add(t, "drop-1", "order.paid", map[string]any{"orderId": "drop-1"})
	got := rd.until(t, 20*time.Second, func(rs []rec) bool { return len(withEventID(rs, paid)) > 0 })
	require.Empty(t, withEventID(got, hold))
	require.Eventually(t, func() bool {
		var published bool
		var topic *string
		err := e.pool.QueryRow(ctx, `SELECT published_at IS NOT NULL, topic FROM outbox WHERE id = $1`, hold).Scan(&published, &topic)
		return err == nil && published && topic == nil
	}, 5*time.Second, 50*time.Millisecond, "hold row dropped: published_at set, topic NULL")
	h := withEventID(got, paid)[0].Headers
	require.Equal(t, "order.paid", h[kafkax.HeaderEventType])
	require.Equal(t, "dticket.events.v1.OrderPaid", h[kafkax.HeaderSchema])
	require.Equal(t, "order", h[kafkax.HeaderAggregate])
	_, err := time.Parse(time.RFC3339, h[kafkax.HeaderOccurredAt])
	require.NoError(t, err)
}

// A record the broker will never take (here a payload over the record limit) is parked: its key stops there
// (the next row of that key waits, so the key keeps its order), every other key keeps moving. Unparked
// after the cause is fixed, the key resumes in order.
func TestRelayParksPermanentRecord(t *testing.T) {
	e := newEnv(t)
	ctx := context.Background()
	e.relay(t, "r1", nil)
	rd := e.reader(t, outboxrelay.TopicOrder)

	big := e.add(t, "park-a", "order.paid", map[string]any{"orderId": "park-a", "pad": strings.Repeat("x", 1_100_000)})
	next := e.add(t, "park-a", "order.cancelled", map[string]any{"orderId": "park-a"})
	other := e.add(t, "park-b", "order.paid", map[string]any{"orderId": "park-b"})

	rd.until(t, 20*time.Second, func(rs []rec) bool { return len(withEventID(rs, other)) > 0 })
	var reason string
	require.Eventually(t, func() bool {
		return e.pool.QueryRow(ctx, `SELECT parked_reason FROM outbox WHERE id = $1 AND parked_at IS NOT NULL`, big).Scan(&reason) == nil
	}, 5*time.Second, 50*time.Millisecond, "the oversize record is parked")
	require.Contains(t, reason, "exceeds")
	time.Sleep(time.Second) // several batches
	got := rd.until(t, time.Second, func([]rec) bool { return true })
	require.Empty(t, withKey(got, "park-a"), "its key is stopped: the later row waits")
	var waiting bool
	require.NoError(t, e.pool.QueryRow(ctx, `SELECT published_at IS NULL FROM outbox WHERE id = $1`, next).Scan(&waiting))
	require.True(t, waiting)

	// fixed (here: the payload is rewritten) and unparked: the key resumes, in order
	_, err := e.pool.Exec(ctx, `UPDATE outbox SET payload = '{"orderId":"park-a"}', parked_at = NULL, parked_reason = NULL WHERE id = $1`, big)
	require.NoError(t, err)
	got = withKey(rd.until(t, 20*time.Second, func(rs []rec) bool { return len(withKey(rs, "park-a")) >= 2 }), "park-a")
	require.Equal(t, []string{big, next}, []string{got[0].Headers[kafkax.HeaderEventID], got[1].Headers[kafkax.HeaderEventID]})
}

// A record just under the old 1 000 000-byte bound, over the producer's limit once framed, followed by a
// row of its key in the same batch: the first is parked before produce, the second is not published (nor
// delivered) before the first is resolved; then the key resumes in order.
func TestRelayParkedRecordStopsItsKeyInBatch(t *testing.T) {
	e := newEnv(t)
	ctx := context.Background()
	rd := e.reader(t, outboxrelay.TopicOrder)
	// written before the relay starts: both rows in its first batch. Key, value (jsonb text) and envelope
	// headers come to 1 000 000 − 30 bytes
	big := e.add(t, "near-a", "order.paid", map[string]any{"orderId": "near-a", "pad": strings.Repeat("x", 999_771)})
	next := e.add(t, "near-a", "order.cancelled", map[string]any{"orderId": "near-a"})
	other := e.add(t, "near-b", "order.paid", map[string]any{"orderId": "near-b"})
	e.relay(t, "r1", nil)

	rd.until(t, 20*time.Second, func(rs []rec) bool { return len(withEventID(rs, other)) > 0 })
	require.Eventually(t, func() bool {
		var parked bool
		return e.pool.QueryRow(ctx, `SELECT parked_at IS NOT NULL FROM outbox WHERE id = $1`, big).Scan(&parked) == nil && parked
	}, 5*time.Second, 50*time.Millisecond, "the oversize record is parked")
	time.Sleep(time.Second)
	got := rd.until(t, time.Second, func([]rec) bool { return true })
	require.Empty(t, withKey(got, "near-a"), "nothing of the key is delivered while it is stopped")
	var pending bool
	require.NoError(t, e.pool.QueryRow(ctx, `SELECT published_at IS NULL FROM outbox WHERE id = $1`, next).Scan(&pending))
	require.True(t, pending)

	_, err := e.pool.Exec(ctx, `UPDATE outbox SET payload = '{"orderId":"near-a"}', parked_at = NULL, parked_reason = NULL WHERE id = $1`, big)
	require.NoError(t, err)
	got = withKey(rd.until(t, 20*time.Second, func(rs []rec) bool { return len(withKey(rs, "near-a")) >= 2 }), "near-a")
	require.Equal(t, []string{big, next}, []string{got[0].Headers[kafkax.HeaderEventID], got[1].Headers[kafkax.HeaderEventID]})
}

// The broker refuses a whole partition batch (the topic's max.message.bytes is below one record of it):
// the refused records are retried one by one, so only the oversize one is parked, its key's later row
// waits, and the other keys of that batch are published.
func TestRelayBrokerRejectionSplitsBeforeParking(t *testing.T) {
	e := newEnv(t)
	ctx := context.Background()
	cl, err := kgo.NewClient(kgo.SeedBrokers(e.brokers))
	require.NoError(t, err)
	defer cl.Close()
	v := "4000"
	resps, err := kadm.NewClient(cl).AlterTopicConfigs(ctx, []kadm.AlterConfig{{Op: kadm.SetConfig, Name: "max.message.bytes", Value: &v}},
		outboxrelay.TopicPayment)
	require.NoError(t, err)
	for _, r := range resps {
		require.NoError(t, r.Err)
	}
	noise := make([]byte, 30_000)
	_, _ = rand.Read(noise)
	// the config change is applied asynchronously: wait until the broker refuses such a record
	require.Eventually(t, func() bool {
		err := cl.ProduceSync(ctx, &kgo.Record{Topic: outboxrelay.TopicPayment, Value: []byte(base64.StdEncoding.EncodeToString(noise))}).FirstErr()
		return kafkax.IsPermanent(err)
	}, 15*time.Second, 200*time.Millisecond, "max.message.bytes in force")
	rd := e.reader(t, outboxrelay.TopicPayment)
	big := e.add(t, "split-a", "refund.approved", map[string]any{"orderId": "split-a", "pad": base64.StdEncoding.EncodeToString(noise)})
	next := e.add(t, "split-a", "refund.failed", map[string]any{"orderId": "split-a"})
	var others []string
	for i := 0; i < 8; i++ {
		others = append(others, e.add(t, fmt.Sprint("split-b", i), "refund.approved", map[string]any{"orderId": fmt.Sprint("split-b", i)}))
	}
	e.relay(t, "r1", nil)

	got := rd.until(t, 30*time.Second, func(rs []rec) bool {
		for _, id := range others {
			if len(withEventID(rs, id)) == 0 {
				return false
			}
		}
		return true
	})
	var reason string
	require.Eventually(t, func() bool {
		return e.pool.QueryRow(ctx, `SELECT parked_reason FROM outbox WHERE id = $1 AND parked_at IS NOT NULL`, big).Scan(&reason) == nil
	}, 5*time.Second, 50*time.Millisecond)
	require.Contains(t, reason, "MESSAGE_TOO_LARGE")
	var parked int
	require.NoError(t, e.pool.QueryRow(ctx, `SELECT count(*) FROM outbox WHERE parked_at IS NOT NULL`).Scan(&parked))
	require.Equal(t, 1, parked, "only the record refused alone is parked")
	require.Empty(t, withKey(got, "split-a"))
	var pending bool
	require.NoError(t, e.pool.QueryRow(ctx, `SELECT published_at IS NULL FROM outbox WHERE id = $1`, next).Scan(&pending))
	require.True(t, pending, "its key waits")
}

// syncBuf is a log sink safe for the relay goroutine and the test.
type syncBuf struct {
	mu sync.Mutex
	b  strings.Builder
}

func (s *syncBuf) Write(p []byte) (int, error) { s.mu.Lock(); defer s.mu.Unlock(); return s.b.Write(p) }
func (s *syncBuf) String() string              { s.mu.Lock(); defer s.mu.Unlock(); return s.b.String() }

// The relay copies the allow-listed headers of the row (dt-vertical, dt-idempotency-key) and nothing else; a
// fixed header never comes from the column.
func TestRelayCopiesAllowedHeaders(t *testing.T) {
	e := newEnv(t)
	ctx := context.Background()
	logs := &syncBuf{}
	p, err := kafkax.NewProducer(kafkax.ProducerConfig{Brokers: []string{e.brokers}, ClientID: "hdrs"})
	require.NoError(t, err)
	r := outboxrelay.New(outboxrelay.Options{Pool: e.pool, Producer: p, Routes: outboxrelay.CommerceRoutes,
		Schema: "public", Holder: "hdrs", Log: slog.New(slog.NewTextHandler(logs, nil))})
	rctx, cancel := context.WithCancel(ctx)
	done := make(chan struct{})
	go func() { _ = r.Run(rctx); close(done) }()
	t.Cleanup(func() { cancel(); <-done; p.Close() })

	var good string
	require.NoError(t, pgx.BeginFunc(ctx, e.pool, func(tx pgx.Tx) error {
		return outbox.AddWith(ctx, tx, "order", "ok-key", "order.paid", map[string]any{"orderId": "ok-key"},
			map[string]string{kafkax.HeaderVertical: "merch", kafkax.HeaderIdempotencyKey: "saga-1:FULFIL:do"})
	}))
	require.NoError(t, e.pool.QueryRow(ctx, `SELECT id::text FROM outbox WHERE key = 'ok-key'`).Scan(&good))
	plain := e.add(t, "plain-key", "order.paid", map[string]any{"orderId": "plain-key"})
	var forged string
	require.NoError(t, e.pool.QueryRow(ctx, `INSERT INTO outbox (id, aggregate, key, type, payload, headers)
      VALUES (gen_random_uuid(), 'order', 'forged-key', 'order.paid', '{}',
              '{"dt-event-id":"forged","x-a":"b","dt-vertical":"merch"}') RETURNING id::text`).Scan(&forged))

	rd := e.reader(t, "dticket.commerce.order.v1")
	got := rd.until(t, 30*time.Second, func(rs []rec) bool {
		return len(withEventID(rs, good)) > 0 && len(withEventID(rs, plain)) > 0 && len(withEventID(rs, forged)) > 0
	})

	g := withEventID(got, good)[0].Headers
	require.Equal(t, "merch", g[kafkax.HeaderVertical])
	require.Equal(t, "saga-1:FULFIL:do", g[kafkax.HeaderIdempotencyKey])
	require.Equal(t, "order.paid", g[kafkax.HeaderEventType])
	require.Equal(t, "order", g[kafkax.HeaderAggregate])
	require.Equal(t, "public", g[kafkax.HeaderSeqSrc])
	require.Equal(t, good, g[kafkax.HeaderEventID])

	pl := withEventID(got, plain)[0].Headers
	require.NotContains(t, pl, kafkax.HeaderVertical)
	require.NotContains(t, pl, kafkax.HeaderIdempotencyKey)

	f := withEventID(got, forged)[0].Headers
	require.Equal(t, "merch", f[kafkax.HeaderVertical])
	require.Equal(t, forged, f[kafkax.HeaderEventID], "the real dt-event-id wins")
	require.NotContains(t, f, "x-a")
	require.NotContains(t, f, kafkax.HeaderIdempotencyKey)

	require.Eventually(t, func() bool { return strings.Count(logs.String(), "level=ERROR") >= 1 }, 5*time.Second, 50*time.Millisecond)
	var errLines []string
	for _, l := range strings.Split(logs.String(), "\n") {
		if strings.Contains(l, "level=ERROR") {
			errLines = append(errLines, l)
		}
	}
	require.Len(t, errLines, 1)
	require.Contains(t, errLines[0], "dt-event-id")
	require.Contains(t, errLines[0], "x-a")
	require.NotContains(t, errLines[0], "dt-vertical")
}
