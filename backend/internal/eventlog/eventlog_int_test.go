//go:build int

package eventlog

import (
	"context"
	"fmt"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	"github.com/twmb/franz-go/pkg/kadm"
	"github.com/twmb/franz-go/pkg/kgo"
	"google.golang.org/protobuf/encoding/protojson"
	"google.golang.org/protobuf/proto"

	eventsv1 "github.com/dticket/backend/gen/dticket/events/v1"
	"github.com/dticket/backend/internal/platform/kafkax"
	"github.com/dticket/backend/internal/platform/outboxrelay"
	"github.com/dticket/backend/internal/testkit"
)

func intStore(t *testing.T, ch *testkit.ClickHouse, db string, short, long int) *Store {
	t.Helper()
	s, err := OpenStore(StoreConfig{Addr: ch.Addr, Username: ch.Username, Password: ch.Password, Database: db, TTLShortDays: short, TTLLongDays: long})
	require.NoError(t, err)
	t.Cleanup(func() { _ = s.Close() })
	return s
}

func count(t *testing.T, s *Store, sql string) uint64 {
	t.Helper()
	var n uint64
	require.NoError(t, s.conn.QueryRow(context.Background(), sql).Scan(&n), sql)
	return n
}

// kMsg is the record the outbox relay publishes for m.
func kMsg(t *testing.T, topic, key, typ string, at time.Time, m proto.Message) *kgo.Record {
	t.Helper()
	b, err := protojson.Marshal(m)
	require.NoError(t, err)
	return &kgo.Record{Topic: topic, Key: []byte(key), Value: b, Headers: []kgo.RecordHeader{
		{Key: kafkax.HeaderEventType, Value: []byte(typ)},
		{Key: kafkax.HeaderSchema, Value: []byte(m.ProtoReflect().Descriptor().FullName())},
		{Key: kafkax.HeaderOccurredAt, Value: []byte(at.UTC().Format("2006-01-02T15:04:05.000Z07:00"))},
	}}
}

// lagOf is the number of records of the group's topics after its committed offsets (the whole topic for a
// partition without a commit) and the sum of the end offsets; ok is false while Kafka cannot answer (the
// group coordinator is not up yet).
func lagOf(adm *kadm.Client, group string, topics []string) (lag, end int64, ok bool) {
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	ends, err := adm.ListEndOffsets(ctx, topics...)
	if err != nil || ends.Error() != nil {
		return 0, 0, false
	}
	committed, err := adm.FetchOffsets(ctx, group)
	if err != nil || committed.Error() != nil {
		return 0, 0, false
	}
	ends.Each(func(o kadm.ListedOffset) {
		end += o.Offset
		c, found := committed.Lookup(o.Topic, o.Partition)
		if !found {
			lag += o.Offset
			return
		}
		lag += o.Offset - c.At
	})
	return lag, end, true
}

func groupLag(t *testing.T, adm *kadm.Client, group string, topics []string) (lag, end int64) {
	t.Helper()
	var ok bool
	for i := 0; i < 50 && !ok; i++ {
		if lag, end, ok = lagOf(adm, group, topics); !ok {
			time.Sleep(200 * time.Millisecond)
		}
	}
	require.True(t, ok, "kafka answers")
	return lag, end
}

func TestEventlogIntegration(t *testing.T) {
	ch := testkit.StartClickHouse(t)
	ctx := context.Background()

	t.Run("the schema is applied once, idempotently, and the TTLs follow the configuration", func(t *testing.T) {
		s := intStore(t, ch, "ev_schema", 90, 400)
		require.Eventually(t, func() bool { return s.Ping(ctx) == nil }, 60*time.Second, 200*time.Millisecond)
		changed, err := s.Migrate(ctx)
		require.NoError(t, err)
		require.Equal(t, []string{"0001_init", "0002_id_indexes", "ttl events 90/400", "ttl rejected 90/400"}, changed)
		changed, err = s.Migrate(ctx)
		require.NoError(t, err)
		require.Empty(t, changed, "a second run changes nothing")
		require.EqualValues(t, 2, count(t, s, "SELECT count() FROM ev_schema.schema_version FINAL"))

		var ddl string
		require.NoError(t, s.conn.QueryRow(ctx, "SELECT create_table_query FROM system.tables WHERE database = 'ev_schema' AND name = 'events'").Scan(&ddl))
		require.Contains(t, ddl, "ReplacingMergeTree")
		require.Contains(t, ddl, "PARTITION BY toYYYYMM(ts)")
		require.Contains(t, ddl, "ORDER BY (toDate(ts), source, type, ts, topic, partition, offset)")
		for _, col := range []string{"order_id", "order_code", "customer_id", "provider_txn_id", "provider_ref", "request_id", "admission_jti", "device_hash", "ip", "seat_id"} {
			require.Contains(t, ddl, "INDEX ix_"+col+" "+col+" TYPE bloom_filter", col)
		}
		require.Contains(t, ddl, "INDEX ix_ticket_id ticket_id TYPE bloom_filter")
		require.Contains(t, ddl, "INDEX ix_attempt_id attempt_id TYPE bloom_filter")
		require.Contains(t, ddl, "toIntervalDay(90)")
		require.Contains(t, ddl, "toIntervalDay(400)")
		t.Log(ddl)

		// another retention, with rows in the table: only the TTLs change, once, and no part is rewritten for
		// it (no MATERIALIZE TTL mutation), also when two replicas start with the new value at the same moment
		require.NoError(t, s.Insert(ctx, []Row{{TS: time.Now().UTC(), Source: SourceDomain, Topic: "t", Type: "x", Payload: "{}"}}, nil))
		s2, s3 := intStore(t, ch, "ev_schema", 30, 60), intStore(t, ch, "ev_schema", 30, 60)
		var both sync.WaitGroup
		var ch2, ch3 []string
		var err2, err3 error
		both.Add(2)
		go func() { defer both.Done(); ch2, err2 = s2.Migrate(ctx) }()
		go func() { defer both.Done(); ch3, err3 = s3.Migrate(ctx) }()
		both.Wait()
		require.NoError(t, err2)
		require.NoError(t, err3)
		require.Contains(t, append(ch2, ch3...), "ttl events 30/60")
		require.Contains(t, append(ch2, ch3...), "ttl rejected 30/60")
		changed, err = s2.Migrate(ctx)
		require.NoError(t, err)
		require.Empty(t, changed)
		have, err := s2.ttlDays(ctx, "events")
		require.NoError(t, err)
		require.Equal(t, []int{30, 60}, have)
		// rejected rows follow their source: audit http / limit records the short time, the rest the long one
		have, err = s2.ttlDays(ctx, "rejected")
		require.NoError(t, err)
		require.Equal(t, []int{30, 60}, have)
		var rddl string
		require.NoError(t, s.conn.QueryRow(ctx, "SELECT create_table_query FROM system.tables WHERE database = 'ev_schema' AND name = 'rejected'").Scan(&rddl))
		require.Contains(t, rddl, "topic = 'dticket.log.audit.v1'")
		require.Contains(t, rddl, "audit.gateway")
		require.EqualValues(t, 0, count(t, s, "SELECT count() FROM system.mutations WHERE database = 'ev_schema'"), "a TTL change starts no mutation")

		// replicas starting together on an empty store
		fresh := intStore(t, ch, "ev_schema_race", 90, 400)
		var wg sync.WaitGroup
		errs := make([]error, 4)
		for i := range errs {
			wg.Add(1)
			go func() { defer wg.Done(); _, errs[i] = fresh.Migrate(ctx) }()
		}
		wg.Wait()
		for _, err := range errs {
			require.NoError(t, err)
		}
		require.EqualValues(t, 2, count(t, fresh, "SELECT count() FROM ev_schema_race.schema_version FINAL"))
		require.EqualValues(t, 0, count(t, fresh, "SELECT count() FROM system.mutations WHERE database = 'ev_schema_race'"))
		changed, err = fresh.Migrate(ctx)
		require.NoError(t, err)
		require.Empty(t, changed)
	})

	t.Run("a replayed batch collapses to one row per offset", func(t *testing.T) {
		s := intStore(t, ch, "ev_replay", 90, 400)
		_, err := s.Migrate(ctx)
		require.NoError(t, err)
		at := time.Date(2026, 12, 4, 3, 0, 0, 0, time.UTC)
		var rows []Row
		for i := 0; i < 500; i++ {
			rows = append(rows, Row{TS: at.Add(time.Duration(i) * time.Millisecond), Source: SourceDomain, Service: "commerce", Type: "order.created",
				Topic: outboxrelay.TopicOrder, Partition: int32(i % 3), Offset: int64(i / 3), OrderID: fmt.Sprintf("order-%d", i),
				Payload: fmt.Sprintf(`{"orderId":"order-%d"}`, i)})
		}
		rej := []Rejected{{TS: at, Topic: outboxrelay.TopicOrder, Partition: 0, Offset: 900, Key: "k", Type: "order.paid", Reason: "payload is not JSON", Payload: "xx"}}
		for i := 0; i < 3; i++ { // the same batch three times: a crash between the insert and the commit, twice
			require.NoError(t, s.Insert(ctx, rows, rej))
		}
		require.EqualValues(t, 500, count(t, s, "SELECT count() FROM ev_replay.events FINAL"))
		require.EqualValues(t, 500, count(t, s, "SELECT uniqExact(topic, `partition`, `offset`) FROM ev_replay.events"))
		require.EqualValues(t, 1, count(t, s, "SELECT count() FROM ev_replay.rejected FINAL"))
		require.GreaterOrEqual(t, count(t, s, "SELECT count() FROM ev_replay.events"), uint64(500))
		// the trace query reads through FINAL too
		got, err := s.Trace(ctx, Query{OrderID: "order-7", From: at.Add(-time.Hour), To: at.Add(time.Hour), Limit: 10})
		require.NoError(t, err)
		require.Len(t, got, 1)
		require.Equal(t, rows[7], got[0])
	})

	t.Run("a row the real store refuses is isolated, the rest is stored", func(t *testing.T) {
		s := intStore(t, ch, "ev_refuse", 90, 400)
		_, err := s.Migrate(ctx)
		require.NoError(t, err)
		at := time.Date(2026, 12, 4, 3, 0, 0, 0, time.UTC)
		// A value the Go client can send and this schema refuses does not exist (every column takes any string /
		// integer; an out-of-range time is not an error for the client: Decode rejects it before). The test
		// table gets a CHECK constraint so that the real server refuses one row with a real row-level error.
		require.NoError(t, s.conn.Exec(ctx, "ALTER TABLE ev_refuse.events ADD CONSTRAINT no_poison CHECK order_id != 'o-2-777'"))
		good := Row{TS: at, Source: SourceDomain, Topic: "t", Type: "order.created", Payload: "{}"}
		bad := good
		bad.Offset, bad.OrderID = 1, "o-2-777"
		err = s.Insert(ctx, []Row{good, bad}, nil)
		require.Error(t, err)
		table, code, row := rowLevel(err)
		t.Logf("the store's error for a refused row: %v (table %s, code %s, row-level %v)", err, table, code, row)
		require.True(t, row)
		require.Equal(t, "events", table)
		require.Equal(t, "ch-469", code)
		require.EqualValues(t, 0, count(t, s, "SELECT count() FROM ev_refuse.events"), "the refused insert stored nothing")

		// a member whose sink is the real store: 20 000 records, one of them refused
		commits := map[int32]int64{}
		var commitCalls int
		cfg := ConsumerConfig{Sink: s, Log: slog.New(slog.NewTextHandler(testWriter{t}, &slog.HandlerOptions{Level: slog.LevelError})),
			Backoff: []time.Duration{10 * time.Millisecond}, IsolateAfter: 2}
		cfg.defaults()
		registerMetrics()
		m := newMember(&cfg, cfg.Log, func(_ context.Context, last []*kgo.Record) error {
			commitCalls++
			for _, r := range last {
				commits[r.Partition] = r.Offset + 1
			}
			return nil
		})
		for p := int32(0); p < 4; p++ {
			m.assign([]topicPartition{{outboxrelay.TopicOrder, p}})
			var recs []*kgo.Record
			for o := 0; o < 5000; o++ {
				r := kMsg(t, outboxrelay.TopicOrder, fmt.Sprintf("key-%d-%d", p, o), "order.created", at.Add(time.Duration(o)*time.Millisecond),
					&eventsv1.OrderCreated{OrderId: fmt.Sprintf("o-%d-%d", p, o), CustomerId: "c", Channel: strings.Repeat("x", 30)})
				r.Partition, r.Offset = p, int64(o)
				if p == 2 && o == 777 {
					r.Value = []byte(`{"orderId":"o-2-777","buyerEmail":"an@example.com","channel":"` + strings.Repeat("y", 8000) + `"}`)
				}
				recs = append(recs, r)
			}
			m.add(topicPartition{outboxrelay.TopicOrder, p}, recs, 5000)
		}
		fctx, cancel := context.WithTimeout(ctx, 60*time.Second)
		defer cancel()
		require.True(t, m.flush(fctx))
		require.Equal(t, map[int32]int64{0: 5000, 1: 5000, 2: 5000, 3: 5000}, commits)
		require.Equal(t, 1, commitCalls, "committed once, after everything was stored")
		require.EqualValues(t, 19999, count(t, s, "SELECT count() FROM ev_refuse.events FINAL WHERE order_id LIKE 'o-%'"))
		require.EqualValues(t, 0, count(t, s, "SELECT count() FROM ev_refuse.events WHERE order_id = 'o-2-777'"))
		var key, reason, payload string
		var part int32
		var off int64
		require.EqualValues(t, 1, count(t, s, "SELECT count() FROM ev_refuse.rejected FINAL"))
		require.NoError(t, s.conn.QueryRow(ctx, "SELECT key, reason, payload, `partition`, `offset` FROM ev_refuse.rejected FINAL").Scan(&key, &reason, &payload, &part, &off))
		require.Equal(t, "key-2-777", key)
		require.EqualValues(t, 2, part)
		require.EqualValues(t, 777, off)
		require.Contains(t, reason, "store refused the row ("+code+")")
		require.Greater(t, len(payload), 8000, "the whole payload, to replay by hand")
		require.Contains(t, payload, "a***@example.com")
	})

	t.Run("kafka to clickhouse to the trace api, a bad record, clickhouse down and back", func(t *testing.T) {
		brokers := testkit.StartKafka(t)
		cl, err := kgo.NewClient(kgo.SeedBrokers(brokers), kgo.RequiredAcks(kgo.AllISRAcks()),
			kgo.RecordPartitioner(kgo.StickyKeyPartitioner(nil)))
		require.NoError(t, err)
		defer cl.Close()
		adm := kadm.NewClient(cl)
		require.NoError(t, kafkax.EnsureTopics(ctx, adm, "development"))

		s := intStore(t, ch, "ev_e2e", 90, 400)
		_, err = s.Migrate(ctx)
		require.NoError(t, err)

		const (
			orderA, orderB = "aaaaaaaa-aaaa-4aaa-8aaa-aaaaaaaaaaaa", "bbbbbbbb-bbbb-4bbb-8bbb-bbbbbbbbbbbb"
			customer       = "cccccccc-cccc-4ccc-8ccc-cccccccccccc"
			codeA          = "DT261204TFFZQK"
			ticket         = "99999999-9999-4999-8999-999999999999"
		)
		at := time.Now().UTC().Add(-10 * time.Minute).Truncate(time.Millisecond)
		recs := []*kgo.Record{
			kMsg(t, outboxrelay.TopicOrder, orderA, "order.created", at, &eventsv1.OrderCreated{OrderId: orderA, CustomerId: customer, AdmissionJti: "jti-a"}),
			kMsg(t, outboxrelay.TopicOrder, orderB, "order.created", at.Add(time.Second), &eventsv1.OrderCreated{OrderId: orderB, CustomerId: customer}),
			kMsg(t, outboxrelay.TopicOrder, orderA, "order.paid", at.Add(2*time.Second), &eventsv1.OrderPaid{OrderId: orderA, CustomerId: customer, PaidAttemptId: "att-1",
				Snapshot: &eventsv1.OrderSnapshot{OrderId: orderA, OrderCode: codeA, BuyerEmail: "an@example.com", BuyerName: "Nguyễn Văn An"}}),
			kMsg(t, outboxrelay.TopicTicket, orderA, "tickets.issued", at.Add(3*time.Second), &eventsv1.TicketsIssued{OrderId: orderA, CustomerId: customer, OrderCode: codeA,
				TicketIds: []string{ticket}, BuyerEmail: "an@example.com", Tickets: []*eventsv1.IssuedTicket{{TicketId: ticket, Code: "DY31QSN2WT"}}}),
			kMsg(t, "dticket.notification.email.v1", orderA, "email.sent", at.Add(4*time.Second), &eventsv1.EmailEvent{EmailId: "e-1", OrderId: orderA, Status: "SENT"}),
			kMsg(t, outboxrelay.TopicOrder, orderB, "order.expired", at.Add(5*time.Second), &eventsv1.OrderExpired{OrderId: orderB, CustomerId: customer}),
			// a record that is not JSON, and a tombstone of a compacted topic
			{Topic: outboxrelay.TopicPayment, Key: []byte(orderA), Value: []byte("\x00garbage an@example.com"), Headers: []kgo.RecordHeader{{Key: kafkax.HeaderEventType, Value: []byte("payment.attempt_failed")}}},
			{Topic: outboxrelay.TopicCustomer, Key: []byte(customer)},
		}
		require.NoError(t, cl.ProduceSync(ctx, recs...).FirstErr())

		log := slog.New(slog.NewTextHandler(testWriter{t}, &slog.HandlerOptions{Level: slog.LevelWarn}))
		cons, err := NewConsumer(ConsumerConfig{Brokers: []string{brokers}, Sink: s, Log: log, MaxRows: 50, FlushInterval: 100 * time.Millisecond,
			Backoff: []time.Duration{100 * time.Millisecond, 300 * time.Millisecond}})
		require.NoError(t, err)
		runCtx, stop := context.WithCancel(ctx)
		done := make(chan struct{})
		go func() { defer close(done); _ = cons.Run(runCtx) }()
		defer func() { stop(); <-done }()

		require.Eventually(t, func() bool { lag, _, ok := lagOf(adm, Group, Topics()); return ok && lag == 0 }, 60*time.Second, 200*time.Millisecond,
			"the group commits every record")
		require.EqualValues(t, 6, count(t, s, "SELECT count() FROM ev_e2e.events FINAL"))
		require.NoError(t, cons.Ping(ctx))

		// the bad record is in rejected (masked), the partition moved on
		var reason, payload, typ string
		require.NoError(t, s.conn.QueryRow(ctx, "SELECT reason, payload, type FROM ev_e2e.rejected FINAL").Scan(&reason, &payload, &typ))
		require.Equal(t, "payload is not JSON", reason)
		require.Equal(t, "payment.attempt_failed", typ)
		require.NotContains(t, payload, "an@example.com")

		m := NewModule(s, staffOK{}, log)
		srv := httptest.NewServer(http.HandlerFunc(m.trace))
		defer srv.Close()
		trace := func(q string) (int, TraceResponse, string) {
			res, err := http.Get(srv.URL + "/v1/admin/trace?" + q)
			require.NoError(t, err)
			defer res.Body.Close()
			var body struct {
				TraceResponse
				Error struct{ Code string }
			}
			require.NoError(t, jsonDecode(res.Body, &body))
			return res.StatusCode, body.TraceResponse, body.Error.Code
		}
		types := func(r TraceResponse) (out []string) {
			for _, it := range r.Items {
				out = append(out, it.Type)
			}
			return out
		}

		// by code: the code is on order.paid and tickets.issued only; the hop brings every event of the order,
		// in time order, and nothing of the customer's other order
		st, byCode, _ := trace("orderCode=" + codeA)
		require.Equal(t, 200, st)
		require.Equal(t, []string{"order.created", "order.paid", "tickets.issued", "email.sent"}, types(byCode))
		require.Equal(t, []string{orderA}, byCode.Links.OrderIDs)
		require.Equal(t, []string{customer}, byCode.Links.CustomerIDs)
		require.Equal(t, []string{"att-1"}, byCode.Links.AttemptIDs)
		require.Equal(t, []string{ticket}, byCode.Links.TicketIDs)
		require.True(t, byCode.Items[0].TS.Equal(at))
		// stored masked: e-mail, the ticket code (an entry credential) and the buyer's name
		require.JSONEq(t, `{"orderId":"`+orderA+`","customerId":"`+customer+`","orderCode":"`+codeA+`","ticketIds":["`+ticket+`"],"buyerEmail":"a***@example.com",
			"tickets":[{"ticketId":"`+ticket+`","code":"*******2WT"}]}`, string(byCode.Items[2].Payload))
		require.Contains(t, string(byCode.Items[1].Payload), `"buyerName":"N. V. A."`)
		require.EqualValues(t, 0, count(t, s, "SELECT count() FROM ev_e2e.events WHERE position(payload, 'DY31QSN2WT') > 0 OR position(payload, 'Nguyễn Văn An') > 0 OR position(payload, 'an@example.com') > 0"))
		// a UUID without a kind: found as what it is
		st, anyID, _ := trace("id=" + ticket)
		require.Equal(t, 200, st)
		require.Equal(t, []string{"tickets.issued"}, types(anyID))
		require.Equal(t, []string{"ticketId"}, anyID.Matched)
		st, anyID, _ = trace("id=" + customer)
		require.Equal(t, 200, st)
		require.Len(t, anyID.Items, 5)
		require.Equal(t, []string{"customerId"}, anyID.Matched)
		st, anyID, _ = trace("id=" + orderA)
		require.Equal(t, 200, st)
		require.Equal(t, types(byCode), types(anyID))
		require.Equal(t, []string{"orderId"}, anyID.Matched)
		st, byID, _ := trace("orderId=" + orderA)
		require.Equal(t, 200, st)
		require.Equal(t, types(byCode), types(byID))
		st, byCustomer, _ := trace("customerId=" + customer)
		require.Equal(t, 200, st)
		require.Equal(t, []string{"order.created", "order.created", "order.paid", "tickets.issued", "order.expired"}, types(byCustomer))
		st, byJTI, _ := trace("jti=jti-a")
		require.Equal(t, 200, st)
		require.Equal(t, []string{"order.created"}, types(byJTI))
		st, none, _ := trace("orderCode=DT000000ZZZZZZ")
		require.Equal(t, 200, st)
		require.Empty(t, none.Items)
		st, window, _ := trace("orderId=" + orderA + "&from=" + at.Add(1500 * time.Millisecond).Format(time.RFC3339Nano)[:19] + "Z&limit=2")
		require.Equal(t, 200, st)
		require.Equal(t, []string{"order.paid", "tickets.issued"}, types(window))
		require.True(t, window.Truncated)
		st, _, code := trace("orderId=x%27%20OR%201=1")
		require.Equal(t, 400, st)
		require.Equal(t, "VALIDATION_FAILED", code)

		// ---- ClickHouse goes away ----
		ch.Stop(t)
		_, endBefore := groupLag(t, adm, Group, Topics())
		var more []*kgo.Record
		for i := 0; i < 120; i++ {
			more = append(more, kMsg(t, outboxrelay.TopicOrder, fmt.Sprintf("o-%d", i), "order.created", at.Add(time.Minute+time.Duration(i)*time.Millisecond),
				&eventsv1.OrderCreated{OrderId: fmt.Sprintf("dddddddd-dddd-4ddd-8ddd-%012d", i), CustomerId: customer}))
		}
		require.NoError(t, cl.ProduceSync(ctx, more...).FirstErr())
		time.Sleep(3 * time.Second) // several failed tries
		lag, end := groupLag(t, adm, Group, Topics())
		require.EqualValues(t, endBefore+120, end)
		require.EqualValues(t, 120, lag, "nothing is committed while the store is down")
		st, _, code = trace("orderId=" + orderA)
		require.Equal(t, 503, st)
		require.Equal(t, "EVENTLOG_UNAVAILABLE", code)
		require.Error(t, s.Ping(ctx))

		// a second member joins while the store is down: the group rebalances, the first member's revoked
		// partitions are dropped uncommitted (their one try fails), still nothing is committed
		cons2, err := NewConsumer(ConsumerConfig{Brokers: []string{brokers}, Sink: s, Log: log, MaxRows: 50, FlushInterval: 100 * time.Millisecond,
			Backoff: []time.Duration{100 * time.Millisecond, 300 * time.Millisecond}, FinalTimeout: time.Second})
		require.NoError(t, err)
		run2, stop2 := context.WithCancel(ctx)
		done2 := make(chan struct{})
		go func() { defer close(done2); _ = cons2.Run(run2) }()
		defer stop2()
		time.Sleep(6 * time.Second) // join, rebalance
		lag, _ = groupLag(t, adm, Group, Topics())
		require.EqualValues(t, 120, lag, "a rebalance while the store is down commits nothing")

		// ---- and comes back: the held batches are stored, then committed ----
		ch.Start(t)
		require.Eventually(t, func() bool { lag, _, ok := lagOf(adm, Group, Topics()); return ok && lag == 0 }, 90*time.Second, 200*time.Millisecond)
		require.EqualValues(t, 126, count(t, s, "SELECT count() FROM ev_e2e.events FINAL"))
		// one insert carries many partitions: far fewer parts than partitions × flushes
		t.Logf("parts written for ev_e2e.events so far: %d", count(t, s, "SELECT count() FROM system.parts WHERE database = 'ev_e2e' AND table = 'events'"))
		require.EqualValues(t, 120, count(t, s, "SELECT uniqExact(order_id) FROM ev_e2e.events WHERE order_id LIKE 'dddddddd-%'"))
		st, byCustomer, _ = trace("customerId=" + customer + "&limit=1000")
		require.Equal(t, 200, st)
		require.Len(t, byCustomer.Items, 125)
		for i := 1; i < len(byCustomer.Items); i++ {
			require.False(t, byCustomer.Items[i].TS.Before(byCustomer.Items[i-1].TS), "time order")
		}

		// two members now; a third joins and the second leaves while records keep coming: nothing is lost or
		// left uncommitted
		cons3, err := NewConsumer(ConsumerConfig{Brokers: []string{brokers}, Sink: s, Log: log, MaxRows: 50, FlushInterval: 100 * time.Millisecond})
		require.NoError(t, err)
		run3, stop3 := context.WithCancel(ctx)
		done3 := make(chan struct{})
		go func() { defer close(done3); _ = cons3.Run(run3) }()
		var burst []*kgo.Record
		for i := 0; i < 300; i++ {
			burst = append(burst, kMsg(t, outboxrelay.TopicOrder, fmt.Sprintf("r-%d", i), "order.created", at.Add(2*time.Minute+time.Duration(i)*time.Millisecond),
				&eventsv1.OrderCreated{OrderId: fmt.Sprintf("eeeeeeee-eeee-4eee-8eee-%012d", i), CustomerId: customer}))
		}
		for i := 0; i < len(burst); i += 50 { // while the rebalances are going on
			require.NoError(t, cl.ProduceSync(ctx, burst[i:i+50]...).FirstErr())
			time.Sleep(150 * time.Millisecond)
			if i == 100 { // a member leaves (SIGTERM): it stores and commits what it holds, the others take over
				stop2()
				<-done2
			}
		}
		require.Eventually(t, func() bool { lag, _, ok := lagOf(adm, Group, Topics()); return ok && lag == 0 }, 90*time.Second, 200*time.Millisecond)
		require.EqualValues(t, 300, count(t, s, "SELECT uniqExact(order_id) FROM ev_e2e.events WHERE order_id LIKE 'eeeeeeee-%'"))
		stop3()
		<-done3
		_, end = groupLag(t, adm, Group, Topics())
		// every record of the topics is one row, one rejected row or the one tombstone
		require.EqualValues(t, end, count(t, s, "SELECT count() FROM ev_e2e.events FINAL")+count(t, s, "SELECT count() FROM ev_e2e.rejected FINAL")+1)
	})
}
