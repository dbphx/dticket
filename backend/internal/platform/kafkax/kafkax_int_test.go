//go:build int

package kafkax

import (
	"context"
	"errors"
	"fmt"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/stretchr/testify/require"
	"github.com/twmb/franz-go/pkg/kadm"
	"github.com/twmb/franz-go/pkg/kgo"
	"go.opentelemetry.io/otel/trace"

	"github.com/dticket/backend/internal/platform/metrics"
	"github.com/dticket/backend/internal/testkit"
)

func admin(t *testing.T, brokers string) *kadm.Client {
	t.Helper()
	cl, err := kgo.NewClient(kgo.SeedBrokers(brokers))
	require.NoError(t, err)
	t.Cleanup(cl.Close)
	return kadm.NewClient(cl)
}

func createTopic(t *testing.T, adm *kadm.Client, name string, partitions int32) {
	t.Helper()
	resp, err := adm.CreateTopic(context.Background(), partitions, 1, nil, name)
	require.NoError(t, err)
	require.NoError(t, resp.Err)
}

func producer(t *testing.T, brokers string) *Producer {
	t.Helper()
	p, err := NewProducer(ProducerConfig{Brokers: []string{brokers}, ClientID: "test"})
	require.NoError(t, err)
	t.Cleanup(p.Close)
	return p
}

// readAll reads n records of topic from its start (no group).
func readAll(t *testing.T, brokers, topic string, n int) []Record {
	t.Helper()
	cl, err := kgo.NewClient(kgo.SeedBrokers(brokers), kgo.ConsumeTopics(topic),
		kgo.ConsumeResetOffset(kgo.NewOffset().AtStart()))
	require.NoError(t, err)
	defer cl.Close()
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	var out []Record
	for len(out) < n {
		f := cl.PollFetches(ctx)
		require.NoError(t, ctx.Err(), "read %s: %d of %d records", topic, len(out), n)
		f.EachRecord(func(r *kgo.Record) { out = append(out, fromKgo(r)) })
	}
	require.Len(t, out, n)
	return out
}

// run starts c and returns a stop func that cancels it and waits for Run to return.
func run(t *testing.T, c *Consumer) (stop func()) {
	t.Helper()
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() { done <- c.Run(ctx) }()
	var once sync.Once
	stop = func() {
		once.Do(func() {
			cancel()
			select {
			case err := <-done:
				require.NoError(t, err)
			case <-time.After(30 * time.Second):
				t.Fatal("consumer did not stop")
			}
		})
	}
	t.Cleanup(stop)
	return stop
}

func committed(t *testing.T, adm *kadm.Client, group, topic string, partition int32) int64 {
	t.Helper()
	os, err := adm.FetchOffsets(context.Background(), group)
	require.NoError(t, err)
	o, ok := os.Lookup(topic, partition)
	if !ok {
		return -1
	}
	return o.At
}

func gauge(t *testing.T, name, group string) float64 {
	t.Helper()
	mfs, err := metrics.Registry().Gather()
	require.NoError(t, err)
	for _, mf := range mfs {
		if mf.GetName() != name {
			continue
		}
		for _, m := range mf.GetMetric() {
			for _, l := range m.GetLabel() {
				if l.GetName() == "group" && l.GetValue() == group {
					return m.GetGauge().GetValue()
				}
			}
		}
	}
	return -1
}

var fast = []time.Duration{10 * time.Millisecond, 10 * time.Millisecond, 10 * time.Millisecond, 10 * time.Millisecond}

func TestPublishSyncOrderedPerKey(t *testing.T) {
	brokers := testkit.StartKafka(t)
	adm := admin(t, brokers)
	createTopic(t, adm, "t.order", 6)
	p := producer(t, brokers)
	const n, keys = 1000, 50
	// in batches, like the relay: each PublishSync is a batch of 100 records over all keys
	for b := 0; b < n/100; b++ {
		msgs := make([]Message, 0, 100)
		for i := b * 100; i < (b+1)*100; i++ {
			msgs = append(msgs, Message{Topic: "t.order", Key: fmt.Sprintf("k%02d", i%keys), Value: []byte(strconv.Itoa(i))})
		}
		require.NoError(t, p.PublishSync(context.Background(), msgs))
	}
	recs := readAll(t, brokers, "t.order", n)
	last := map[string]int{}
	part := map[string]int32{}
	parts := map[int32]bool{}
	for _, r := range recs {
		v, err := strconv.Atoi(string(r.Value))
		require.NoError(t, err)
		if prev, ok := last[r.Key]; ok {
			require.Greater(t, v, prev, "key %s out of order", r.Key)
			require.Equal(t, part[r.Key], r.Partition, "key %s on two partitions", r.Key)
		}
		last[r.Key], part[r.Key] = v, r.Partition
		parts[r.Partition] = true
	}
	require.Len(t, last, keys)
	require.Greater(t, len(parts), 1, "keys spread over partitions")
}

func TestConsumerCommitsAfterHandler(t *testing.T) {
	brokers := testkit.StartKafka(t)
	adm := admin(t, brokers)
	createTopic(t, adm, "t.commit", 3)
	createTopic(t, adm, DLQTopic("g-commit"), 1)
	p := producer(t, brokers)
	const n = 30
	msgs := make([]Message, n)
	for i := range msgs {
		msgs[i] = Message{Topic: "t.commit", Key: fmt.Sprintf("k%d", i%5), Value: []byte(strconv.Itoa(i))}
	}
	require.NoError(t, p.PublishSync(context.Background(), msgs))

	const target = "17"
	var mu sync.Mutex
	seen := map[string]int{}
	failed := make(chan struct{})
	var failOnce sync.Once
	c1, err := NewConsumer(ConsumerConfig{Brokers: []string{brokers}, Group: "g-commit", Topics: []string{"t.commit"}, DLQ: true,
		// long waits: c1 is stopped while it waits to retry the target
		Backoff: []time.Duration{time.Minute, time.Minute, time.Minute, time.Minute},
		Handle: func(_ context.Context, r Record) error {
			if string(r.Value) == target {
				failOnce.Do(func() { close(failed) })
				return errors.New("transient")
			}
			mu.Lock()
			seen[string(r.Value)]++
			mu.Unlock()
			return nil
		}})
	require.NoError(t, err)
	stop1 := run(t, c1)
	select {
	case <-failed:
	case <-time.After(60 * time.Second):
		t.Fatal("target not delivered")
	}
	time.Sleep(500 * time.Millisecond) // the other partitions finish
	stop1()                            // the consumer goes away while the target is unfinished

	redelivered := make(chan struct{})
	var redOnce sync.Once
	c2, err := NewConsumer(ConsumerConfig{Brokers: []string{brokers}, Group: "g-commit", Topics: []string{"t.commit"}, DLQ: true,
		Backoff: fast,
		Handle: func(_ context.Context, r Record) error {
			mu.Lock()
			seen[string(r.Value)]++
			mu.Unlock()
			if string(r.Value) == target {
				redOnce.Do(func() { close(redelivered) })
			}
			return nil
		}})
	require.NoError(t, err)
	run(t, c2)
	select {
	case <-redelivered:
	case <-time.After(60 * time.Second):
		t.Fatal("the unfinished record was not redelivered after the restart")
	}
	require.Eventually(t, func() bool {
		mu.Lock()
		defer mu.Unlock()
		return len(seen) == n
	}, 30*time.Second, 50*time.Millisecond, "every record handled (none lost)")
	mu.Lock()
	require.Equal(t, 1, seen[target])
	mu.Unlock()
}

func TestConsumerRetryThenDLQ(t *testing.T) {
	brokers := testkit.StartKafka(t)
	adm := admin(t, brokers)
	const g = "g-dlq"
	createTopic(t, adm, "t.dlq", 1)
	_, err := EnsureTopicsReport(context.Background(), adm, "development", []Topic{DLQTopicConfig(g)})
	require.NoError(t, err)
	p := producer(t, brokers)
	require.NoError(t, p.PublishSync(context.Background(), []Message{
		{Topic: "t.dlq", Key: "o1", Value: []byte("bad"), Headers: map[string]string{HeaderEventID: "e-bad", HeaderEventType: "order.paid"}},
		{Topic: "t.dlq", Key: "o1", Value: []byte("next")},
	}))

	var tries atomic.Int32
	next := make(chan struct{})
	c, err := NewConsumer(ConsumerConfig{Brokers: []string{brokers}, Group: g, Topics: []string{"t.dlq"}, DLQ: true, Backoff: fast,
		Handle: func(_ context.Context, r Record) error {
			switch string(r.Value) {
			case "bad":
				tries.Add(1)
				return errors.New("boom")
			case "next":
				close(next)
			}
			return nil
		}})
	require.NoError(t, err)
	stop := run(t, c)
	select {
	case <-next:
	case <-time.After(60 * time.Second):
		t.Fatal("the partition did not move past the failing record")
	}
	require.EqualValues(t, MaxTries, tries.Load())

	d := readAll(t, brokers, DLQTopic(g), 1)[0]
	require.Equal(t, "o1", d.Key)
	require.Equal(t, "bad", string(d.Value))
	require.Equal(t, "t.dlq", d.Headers[HeaderDLQTopic])
	require.Equal(t, "0", d.Headers[HeaderDLQPartition])
	require.Equal(t, "0", d.Headers[HeaderDLQOffset])
	require.Equal(t, "*errors.errorString: boom", d.Headers[HeaderDLQError])
	require.Equal(t, "e-bad", d.Headers[HeaderEventID], "original headers kept")
	require.Eventually(t, func() bool { return committed(t, adm, g, "t.dlq", 0) == 2 }, 20*time.Second, 50*time.Millisecond,
		"offset committed past the DLQ record")
	stop()

	// replay: back to the original topic, original headers, no dt-dlq-*
	n, err := ReplayDLQ(context.Background(), []string{brokers}, Security{}, g, -1, nil)
	require.NoError(t, err)
	require.Equal(t, 1, n)
	all := readAll(t, brokers, "t.dlq", 3)
	r := all[2]
	require.Equal(t, "o1", r.Key)
	require.Equal(t, "bad", string(r.Value))
	require.Equal(t, "e-bad", r.Headers[HeaderEventID])
	for k := range r.Headers {
		require.False(t, strings.HasPrefix(k, "dt-dlq-"), k)
	}
}

func TestBlockingConsumerNeverSkips(t *testing.T) {
	brokers := testkit.StartKafka(t)
	adm := admin(t, brokers)
	const g = "g-block"
	createTopic(t, adm, "t.block", 1)
	p := producer(t, brokers)
	require.NoError(t, p.PublishSync(context.Background(), []Message{
		{Topic: "t.block", Key: "e1", Value: []byte("a")},
		{Topic: "t.block", Key: "e1", Value: []byte("x")},
		{Topic: "t.block", Key: "e2", Value: []byte("y")}, // another key, same partition
	}))

	var fix atomic.Bool
	var xTries atomic.Int32
	var mu sync.Mutex
	var handled []string
	c, err := NewConsumer(ConsumerConfig{Brokers: []string{brokers}, Group: g, Topics: []string{"t.block"}, Blocking: true,
		Backoff: fast, BlockedRetry: 50 * time.Millisecond,
		Handle: func(_ context.Context, r Record) error {
			if string(r.Value) == "x" && !fix.Load() {
				xTries.Add(1)
				return errors.New("projection apply failed")
			}
			mu.Lock()
			handled = append(handled, string(r.Value))
			mu.Unlock()
			return nil
		}})
	require.NoError(t, err)
	run(t, c)
	require.Eventually(t, func() bool { return xTries.Load() >= MaxTries+5 }, 30*time.Second, 20*time.Millisecond,
		"the failing record keeps being retried")
	require.Equal(t, 1.0, gauge(t, "dticket_kafka_consumer_blocked", g))
	mu.Lock()
	require.Equal(t, []string{"a"}, handled, "later records of the partition are not handled")
	mu.Unlock()
	require.Eventually(t, func() bool { return committed(t, adm, g, "t.block", 0) == 1 }, 10*time.Second, 50*time.Millisecond,
		"the records before the blocked one are committed, the blocked one is not")

	fix.Store(true)
	require.Eventually(t, func() bool {
		mu.Lock()
		defer mu.Unlock()
		return len(handled) == 3
	}, 10*time.Second, 20*time.Millisecond)
	mu.Lock()
	require.Equal(t, []string{"a", "x", "y"}, handled)
	mu.Unlock()
	require.Equal(t, 0.0, gauge(t, "dticket_kafka_consumer_blocked", g))
	require.Eventually(t, func() bool { return committed(t, adm, g, "t.block", 0) == 3 }, 10*time.Second, 50*time.Millisecond)
}

func TestInboxDedupes(t *testing.T) {
	ctx := context.Background()
	conn, err := pgx.Connect(ctx, testkit.StartPG(t))
	require.NoError(t, err)
	t.Cleanup(func() { _ = conn.Close(ctx) })
	// the table of the outbox v2 migration (plan services-split, "Outbox and relay")
	_, err = conn.Exec(ctx, `CREATE TABLE IF NOT EXISTS inbox (consumer text NOT NULL, event_id uuid NOT NULL,
		received_at timestamptz NOT NULL DEFAULT now(), PRIMARY KEY (consumer, event_id))`)
	require.NoError(t, err)

	inbox := func(consumer, id string, commit bool) bool {
		tx, err := conn.Begin(ctx)
		require.NoError(t, err)
		fresh, err := Inbox(ctx, tx, consumer, id)
		require.NoError(t, err)
		if commit {
			require.NoError(t, tx.Commit(ctx))
		} else {
			require.NoError(t, tx.Rollback(ctx))
		}
		return fresh
	}
	const id = "0193a1b2-c3d4-7e5f-8a9b-0c1d2e3f4a5b"
	require.True(t, inbox("ticketing", id, true))
	require.False(t, inbox("ticketing", id, true), "a redelivery is not fresh")
	require.True(t, inbox("notification", id, false), "another consumer of the same event is fresh")
	require.True(t, inbox("notification", id, true), "a rolled-back effect leaves no inbox row")
	require.False(t, inbox("notification", id, true))

	tx, err := conn.Begin(ctx)
	require.NoError(t, err)
	for _, bad := range []string{"", "not-a-uuid"} {
		_, err = Inbox(ctx, tx, "ticketing", bad)
		require.ErrorIs(t, err, ErrPermanent, "a missing or malformed dt-event-id goes straight to the DLQ")
	}
	require.NoError(t, tx.Commit(ctx), "the check runs before any SQL: the transaction is intact")
}

func TestEnsureTopicsIdempotent(t *testing.T) {
	brokers := testkit.StartKafka(t)
	adm := admin(t, brokers)
	ctx := context.Background()

	changes, err := EnsureTopicsReport(ctx, adm, "development", Topics)
	require.NoError(t, err)
	require.Len(t, changes, len(Topics), "every topic created")
	// a topic just created may be missing from the metadata of the broker asked for a moment
	var details kadm.TopicDetails
	require.Eventually(t, func() bool {
		details, err = adm.ListTopics(ctx)
		if err != nil {
			return false
		}
		for _, tp := range Topics {
			if d, ok := details[tp.Name]; !ok || len(d.Partitions) != int(tp.PartitionsDev) {
				return false
			}
		}
		return true
	}, 15*time.Second, 200*time.Millisecond, "every topic of the table is listed with its dev partitions")
	require.Contains(t, details, AuditTopic)
	cfgs, err := adm.DescribeTopicConfigs(ctx, "dticket.catalog.event-state.v1", "dticket.commerce.order.v1", DLQTopic("ticketing"))
	require.NoError(t, err)
	want := map[string]map[string]string{
		"dticket.catalog.event-state.v1": {"cleanup.policy": "compact", "min.compaction.lag.ms": "3600000"},
		"dticket.commerce.order.v1":      {"cleanup.policy": "delete", "retention.ms": "604800000"},
		DLQTopic("ticketing"):            {"cleanup.policy": "delete", "retention.ms": "2592000000"},
	}
	for _, rc := range cfgs {
		require.NoError(t, rc.Err)
		for k, v := range want[rc.Name] {
			found := false
			for _, x := range rc.Configs {
				if x.Key == k {
					require.Equal(t, v, *x.Value, "%s %s", rc.Name, k)
					found = true
				}
			}
			require.True(t, found, "%s %s", rc.Name, k)
		}
	}

	changes, err = EnsureTopicsReport(ctx, adm, "development", Topics)
	require.NoError(t, err)
	require.Empty(t, changes, "second run changes nothing")
	require.NoError(t, EnsureTopics(ctx, adm, "development"))

	// drift is repaired: a config changed by hand, and fewer partitions than the table
	v := "1000"
	_, err = adm.AlterTopicConfigs(ctx, []kadm.AlterConfig{{Op: kadm.SetConfig, Name: "retention.ms", Value: &v}}, "dticket.commerce.order.v1")
	require.NoError(t, err)
	createTopic(t, adm, "t.grow", 1)
	changes, err = EnsureTopicsReport(ctx, adm, "development", append([]Topic{{Name: "t.grow", PartitionsDev: 3, PartitionsProd: 3}}, Topics...))
	require.NoError(t, err)
	require.ElementsMatch(t, []string{"partitions t.grow 1→3",
		`config dticket.commerce.order.v1 retention.ms=604800000 (was "1000")`}, changes)
	changes, err = EnsureTopicsReport(ctx, adm, "development", Topics)
	require.NoError(t, err)
	require.Empty(t, changes)
}

func TestTraceHeadersInjected(t *testing.T) {
	brokers := testkit.StartKafka(t)
	adm := admin(t, brokers)
	createTopic(t, adm, "t.trace", 1)
	createTopic(t, adm, DLQTopic("g-trace"), 1)
	p := producer(t, brokers)

	tid, _ := trace.TraceIDFromHex("4bf92f3577b34da6a3ce929d0e0e4736")
	sid, _ := trace.SpanIDFromHex("00f067aa0ba902b7")
	ctx := trace.ContextWithSpanContext(context.Background(), trace.NewSpanContext(trace.SpanContextConfig{
		TraceID: tid, SpanID: sid, TraceFlags: trace.FlagsSampled}))
	stored := "00-0af7651916cd43dd8448eb211c80319c-b7ad6b7169203331-01" // the outbox row's own traceparent wins
	require.NoError(t, p.PublishSync(ctx, []Message{
		{Topic: "t.trace", Key: "o1", Value: []byte("1")},
		{Topic: "t.trace", Key: "o1", Value: []byte("2"), Headers: map[string]string{HeaderTraceParent: stored}},
	}))
	recs := readAll(t, brokers, "t.trace", 2)
	require.Equal(t, "00-4bf92f3577b34da6a3ce929d0e0e4736-00f067aa0ba902b7-01", recs[0].Headers[HeaderTraceParent])
	require.Equal(t, stored, recs[1].Headers[HeaderTraceParent])

	got := make(chan trace.SpanContext, 2)
	c, err := NewConsumer(ConsumerConfig{Brokers: []string{brokers}, Group: "g-trace", Topics: []string{"t.trace"}, DLQ: true, Backoff: fast,
		Handle: func(ctx context.Context, _ Record) error {
			got <- trace.SpanContextFromContext(ctx)
			return nil
		}})
	require.NoError(t, err)
	run(t, c)
	for _, want := range []string{"4bf92f3577b34da6a3ce929d0e0e4736", "0af7651916cd43dd8448eb211c80319c"} {
		select {
		case sc := <-got:
			require.True(t, sc.IsRemote(), "the handler's context carries the producer's span as remote parent")
			require.Equal(t, want, sc.TraceID().String())
		case <-time.After(60 * time.Second):
			t.Fatal("record not handled")
		}
	}
}

// Two members, records flowing while members join and leave: every record is handled, and for every key a
// record is handled for the first time only after all earlier records of its key (no commit over a gap,
// per-key order). Redeliveries after a rebalance are allowed (at least once).
func TestConsumerRebalanceKeepsOrderNoLoss(t *testing.T) {
	brokers := testkit.StartKafka(t)
	adm := admin(t, brokers)
	const g, topic, keys, perKey = "g-rebal", "t.rebal", 24, 150
	createTopic(t, adm, topic, 6)
	createTopic(t, adm, DLQTopic(g), 1)
	p := producer(t, brokers)

	var mu sync.Mutex
	maxSeen := map[string]int{}
	var gaps []string
	handled, dups := 0, 0
	handle := func(_ context.Context, r Record) error {
		time.Sleep(time.Millisecond)
		v, err := strconv.Atoi(string(r.Value))
		if err != nil {
			return err
		}
		mu.Lock()
		defer mu.Unlock()
		m, ok := maxSeen[r.Key]
		if !ok {
			m = -1
		}
		switch {
		case v > m+1:
			gaps = append(gaps, fmt.Sprintf("%s: %d after %d", r.Key, v, m))
			maxSeen[r.Key] = v
		case v == m+1:
			maxSeen[r.Key] = v
			handled++
		default:
			dups++
		}
		return nil
	}
	member := func() (stop func()) {
		c, err := NewConsumer(ConsumerConfig{Brokers: []string{brokers}, Group: g, Topics: []string{topic}, DLQ: true,
			Backoff: fast, Handle: handle})
		require.NoError(t, err)
		return run(t, c)
	}

	produced := make(chan struct{})
	go func() {
		defer close(produced)
		for i := 0; i < perKey; i++ {
			msgs := make([]Message, keys)
			for k := range msgs {
				msgs[k] = Message{Topic: topic, Key: fmt.Sprintf("k%02d", k), Value: []byte(strconv.Itoa(i))}
			}
			if err := p.PublishSync(context.Background(), msgs); err != nil {
				t.Errorf("publish: %v", err)
				return
			}
			time.Sleep(20 * time.Millisecond)
		}
	}()

	stopA := member()
	time.Sleep(700 * time.Millisecond)
	stopB := member() // joins mid-stream
	time.Sleep(1200 * time.Millisecond)
	stopB() // leaves mid-stream
	time.Sleep(500 * time.Millisecond)
	stopC := member()
	time.Sleep(700 * time.Millisecond)
	stopA() // the first member leaves, C takes everything
	<-produced

	require.Eventually(t, func() bool {
		mu.Lock()
		defer mu.Unlock()
		return handled+len(gaps) >= keys*perKey
	}, 60*time.Second, 50*time.Millisecond, "every record handled")
	stopC()
	mu.Lock()
	defer mu.Unlock()
	require.Empty(t, gaps, "a record was handled before an earlier record of its key")
	require.Equal(t, keys*perKey, handled)
	t.Logf("handled %d, redelivered %d", handled, dups)
}
