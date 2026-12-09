//go:build int

package tickets_test

import (
	"context"
	"encoding/json"
	"fmt"
	"log/slog"
	"strconv"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/stretchr/testify/require"
	"github.com/twmb/franz-go/pkg/kadm"
	"github.com/twmb/franz-go/pkg/kgo"
	"google.golang.org/protobuf/encoding/protojson"
	"google.golang.org/protobuf/types/known/timestamppb"

	eventsv1 "github.com/dticket/backend/gen/dticket/events/v1"
	"github.com/dticket/backend/internal/jobs"
	"github.com/dticket/backend/internal/platform"
	"github.com/dticket/backend/internal/platform/kafkax"
	"github.com/dticket/backend/internal/testkit"
	"github.com/dticket/backend/internal/tickets"
)

// kenv is PG + Kafka with the three pools ticketing runs on: svc (svc_ticketing, search_path=ticketing: the
// service), inproc (the owner with search_path=ticketing: the monolith's TICKETING_MODE=inprocess runner) and
// owner (the owner with search_path=public: payments' transaction).
type kenv struct {
	svc, inproc, owner *pgxpool.Pool
	brokers            string
	prod               *kafkax.Producer
}

func startKafkaEnv(t *testing.T) *kenv {
	t.Helper()
	t.Parallel()
	var base, brokers string
	var wg sync.WaitGroup
	wg.Add(2)
	go func() { defer wg.Done(); base = testkit.StartPG(t) }()
	go func() { defer wg.Done(); brokers = testkit.StartKafka(t) }()
	wg.Wait()
	if t.Failed() {
		t.FailNow()
	}
	cl, err := kgo.NewClient(kgo.SeedBrokers(brokers))
	require.NoError(t, err)
	require.NoError(t, kafkax.EnsureTopics(bg, kadm.NewClient(cl), "development"))
	cl.Close()
	pool := func(url string) *pgxpool.Pool {
		p, err := platform.NewPGPool(bg, url, 10, 5*time.Second)
		require.NoError(t, err)
		t.Cleanup(p.Close)
		return p
	}
	inprocURL, err := platform.WithSearchPath(base, tickets.Schema)
	require.NoError(t, err)
	prod, err := kafkax.NewProducer(kafkax.ProducerConfig{Brokers: []string{brokers}, ClientID: "test"})
	require.NoError(t, err)
	t.Cleanup(prod.Close)
	return &kenv{svc: pool(testkit.ServiceURL(t, base, tickets.Schema)), inproc: pool(inprocURL), owner: pool(base),
		brokers: brokers, prod: prod}
}

// snapshot is a paid order of three items (seated A-1, zone VIP-A, GA) with synthetic ids: ticketing reads
// nothing of commerce, so no order row exists.
func snapshot() *eventsv1.OrderSnapshot {
	o := uuid.NewString()
	item := func(name, seat, zone string) *eventsv1.OrderSnapshotItem {
		return &eventsv1.OrderSnapshotItem{OrderItemId: uuid.NewString(), TicketTypeId: uuid.NewString(), TicketTypeName: name,
			SeatLabel: seat, ZoneCode: zone, UnitPrice: 375000}
	}
	return &eventsv1.OrderSnapshot{OrderId: o, OrderCode: "DT26110001", CustomerId: uuid.NewString(), EventId: uuid.NewString(),
		ShowId: uuid.NewString(), BuyerEmail: "buyer@example.com", EventTitle: "Đêm nhạc", VenueName: "Nhà hát Lớn",
		VenueAddress: "TP. Hồ Chí Minh", ShowStartsAt: timestamppb.New(time.Date(2026, 12, 28, 13, 0, 0, 0, time.UTC)),
		Total: 1125000, Items: []*eventsv1.OrderSnapshotItem{item("Ghế ngồi", "A-1", ""), item("Khu đứng", "", "VIP-A"), item("Vé thường", "", "")}}
}

// publish writes one order event record as the relay would (key orderId, envelope headers, dt-seq).
func (e *kenv) publish(t *testing.T, typ, orderID, eventID string, seq int64, value []byte) {
	t.Helper()
	require.NoError(t, e.prod.PublishSync(bg, []kafkax.Message{{Topic: tickets.TopicOrder, Key: orderID, Value: value,
		Headers: map[string]string{kafkax.HeaderEventID: eventID, kafkax.HeaderEventType: typ, kafkax.HeaderAggregate: "order",
			kafkax.HeaderSeq: strconv.FormatInt(seq, 10), kafkax.HeaderSeqSrc: "public"}}}))
}

func paidValue(t *testing.T, s *eventsv1.OrderSnapshot) []byte {
	t.Helper()
	b, err := protojson.Marshal(&eventsv1.OrderPaid{OrderId: s.OrderId, CustomerId: s.CustomerId, ShowId: s.ShowId, EventId: s.EventId,
		Total: s.Total, PaidAttemptId: uuid.NewString(), Snapshot: s})
	require.NoError(t, err)
	return b
}

func eventID() string { return uuid.Must(uuid.NewV7()).String() }

// consume runs the ticketing consumer on pool until the test ends.
func (e *kenv) consume(t *testing.T, pool *pgxpool.Pool) { e.consumeLog(t, pool, nil) }

func (e *kenv) consumeLog(t *testing.T, pool *pgxpool.Pool, log *slog.Logger) {
	t.Helper()
	c, err := kafkax.NewConsumer(tickets.NewConsumer(pool, log).Config([]string{e.brokers}))
	require.NoError(t, err)
	ctx, cancel := context.WithCancel(bg)
	done := make(chan struct{})
	go func() { _ = c.Run(ctx); close(done) }()
	t.Cleanup(func() { cancel(); <-done })
}

// runner runs tickets.issue on pool until the test ends.
func (e *kenv) runner(t *testing.T, pool *pgxpool.Pool) {
	t.Helper()
	r := jobs.NewRunner(pool, nil)
	r.PollInterval = 50 * time.Millisecond
	svc := tickets.NewService(pool, nil)
	svc.Signer = testkit.TicketSigner(t)
	svc.Register(r)
	ctx, cancel := context.WithCancel(bg)
	done := make(chan struct{})
	go func() { _ = r.Run(ctx); close(done) }()
	t.Cleanup(func() { cancel(); <-done })
}

func (e *kenv) n(t *testing.T, sql string, args ...any) int {
	t.Helper()
	var n int
	require.NoError(t, e.owner.QueryRow(bg, sql, args...).Scan(&n))
	return n
}

func (e *kenv) state(t *testing.T, orderID string) string {
	t.Helper()
	var s string
	err := e.owner.QueryRow(bg, `SELECT status FROM ticketing.order_state WHERE order_id = $1`, orderID).Scan(&s)
	if err == pgx.ErrNoRows {
		return ""
	}
	require.NoError(t, err)
	return s
}

// issuedRecords reads the tickets.issued records of orderID on the ticket topic (from its start, until the
// topic's end at the time of the call).
func (e *kenv) issuedRecords(t *testing.T, orderID string) []*eventsv1.TicketsIssued {
	t.Helper()
	cl, err := kgo.NewClient(kgo.SeedBrokers(e.brokers))
	require.NoError(t, err)
	defer cl.Close()
	ends, err := kadm.NewClient(cl).ListEndOffsets(bg, "dticket.ticketing.ticket.v1")
	require.NoError(t, err)
	parts := map[int32]kgo.Offset{}
	want := map[int32]int64{}
	ends.Each(func(o kadm.ListedOffset) {
		if o.Offset > 0 {
			parts[o.Partition], want[o.Partition] = kgo.NewOffset().AtStart(), o.Offset
		}
	})
	if len(parts) == 0 {
		return nil
	}
	rc, err := kgo.NewClient(kgo.SeedBrokers(e.brokers), kgo.ConsumePartitions(map[string]map[int32]kgo.Offset{"dticket.ticketing.ticket.v1": parts}))
	require.NoError(t, err)
	defer rc.Close()
	ctx, cancel := context.WithTimeout(bg, 20*time.Second)
	defer cancel()
	var out []*eventsv1.TicketsIssued
	for len(want) > 0 {
		f := rc.PollFetches(ctx)
		require.NoError(t, ctx.Err())
		f.EachRecord(func(r *kgo.Record) {
			if r.Offset+1 >= want[r.Partition] {
				delete(want, r.Partition)
			}
			if string(r.Key) != orderID {
				return
			}
			var ev eventsv1.TicketsIssued
			require.NoError(t, protojson.Unmarshal(r.Value, &ev))
			out = append(out, &ev)
		})
	}
	return out
}

// order.paid delivered 3 times (the same record twice, as after a consumer crash before its commit, and a
// second copy with another event id, as a duplicate publish) → one snapshot, one job, one ticket per item,
// one tickets.issued on the ticket topic.
func TestOrderPaidIssuesTicketsOnce(t *testing.T) {
	e := startKafkaEnv(t)
	s := snapshot()
	v := paidValue(t, s)
	id := eventID()
	e.publish(t, "order.paid", s.OrderId, id, 10, v)
	e.publish(t, "order.paid", s.OrderId, id, 10, v)
	e.publish(t, "order.paid", s.OrderId, eventID(), 10, v)
	ctx, cancel := context.WithCancel(bg)
	done := make(chan struct{})
	go func() {
		_ = tickets.Run(ctx, tickets.RunOptions{Pool: e.svc, Brokers: []string{e.brokers}, Producer: e.prod, PollInterval: 50 * time.Millisecond,
			Signer: testkit.TicketSigner(t)})
		close(done)
	}()
	t.Cleanup(func() { cancel(); <-done })

	require.Eventually(t, func() bool {
		return e.n(t, `SELECT count(*) FROM ticketing.outbox WHERE type = 'tickets.issued' AND key = $1 AND published_at IS NOT NULL`, s.OrderId) == 1
	}, 30*time.Second, 100*time.Millisecond)
	// every copy consumed (two distinct event ids in the inbox), and still one of everything
	require.Eventually(t, func() bool {
		return e.n(t, `SELECT count(*) FROM ticketing.inbox WHERE consumer = 'ticketing'`) == 2
	}, 10*time.Second, 50*time.Millisecond)
	require.Equal(t, 3, e.n(t, `SELECT count(*) FROM ticketing.ticket WHERE order_id = $1`, s.OrderId))
	require.Equal(t, 3, e.n(t, `SELECT count(DISTINCT order_item_id) FROM ticketing.ticket WHERE order_id = $1`, s.OrderId))
	require.Equal(t, 1, e.n(t, `SELECT count(*) FROM ticketing.order_snapshot WHERE order_id = $1`, s.OrderId))
	require.Equal(t, 1, e.n(t, `SELECT count(*) FROM ticketing.job WHERE queue = 'tickets.issue' AND dedupe_key = $1 AND done_at IS NOT NULL`,
		"tickets.issue:"+s.OrderId))
	require.Equal(t, 1, e.n(t, `SELECT count(*) FROM ticketing.outbox WHERE type = 'tickets.issued' AND key = $1`, s.OrderId))
	require.Equal(t, tickets.StatusPaid, e.state(t, s.OrderId))

	recs := e.issuedRecords(t, s.OrderId)
	require.Len(t, recs, 1, "one tickets.issued per order")
	ev := recs[0]
	require.Equal(t, s.EventId, ev.EventId)
	require.Equal(t, "buyer@example.com", ev.BuyerEmail)
	require.Equal(t, "Đêm nhạc", ev.EventTitle)
	require.Equal(t, int64(1125000), ev.Total)
	require.Len(t, ev.Tickets, 3)
	var codes []string
	require.NoError(t, pgxCollect(e.owner, &codes, `SELECT code FROM ticketing.ticket WHERE order_id = $1`, s.OrderId))
	for i, tk := range ev.Tickets {
		require.Equal(t, s.Items[i].OrderItemId, tk.OrderItemId, "snapshot item order")
		require.Equal(t, s.Items[i].TicketTypeName, tk.TicketTypeName)
		require.Equal(t, s.Items[i].SeatLabel, tk.SeatLabel)
		require.Equal(t, s.Items[i].ZoneCode, tk.ZoneCode)
		require.Contains(t, codes, tk.Code)
	}
}

// order.paid then order.refunded, both consumed before the job runs → the job finds REFUNDED and issues
// nothing; an old order.paid replayed afterwards (a lower seq, another event id) does not undo the refund.
func TestRefundBeforeIssueSkips(t *testing.T) {
	e := startKafkaEnv(t)
	s := snapshot()
	e.publish(t, "order.paid", s.OrderId, eventID(), 10, paidValue(t, s))
	refunded, err := json.Marshal(map[string]any{"orderId": s.OrderId, "customerId": s.CustomerId, "showId": s.ShowId,
		"refundId": uuid.NewString(), "amount": "1125000", "refundedAmount": "1125000"})
	require.NoError(t, err)
	e.publish(t, "order.refunded", s.OrderId, eventID(), 11, refunded)
	e.consume(t, e.svc)
	require.Eventually(t, func() bool { return e.state(t, s.OrderId) == tickets.StatusRefunded }, 30*time.Second, 50*time.Millisecond)

	e.publish(t, "order.paid", s.OrderId, eventID(), 10, paidValue(t, s)) // a DLQ replay of the old paid
	require.Eventually(t, func() bool {
		return e.n(t, `SELECT count(*) FROM ticketing.inbox WHERE consumer = 'ticketing'`) == 3
	}, 10*time.Second, 50*time.Millisecond)
	require.Equal(t, tickets.StatusRefunded, e.state(t, s.OrderId), "a lower seq never moves the state back")

	e.runner(t, e.svc)
	require.Eventually(t, func() bool {
		return e.n(t, `SELECT count(*) FROM ticketing.job WHERE dedupe_key = $1 AND done_at IS NOT NULL`, "tickets.issue:"+s.OrderId) == 1
	}, 10*time.Second, 50*time.Millisecond)
	require.Equal(t, 0, e.n(t, `SELECT count(*) FROM ticketing.ticket WHERE order_id = $1`, s.OrderId))
	require.Equal(t, 0, e.n(t, `SELECT count(*) FROM ticketing.outbox WHERE type = 'tickets.issued' AND key = $1`, s.OrderId))
}

// The switch window: the monolith (TICKETING_MODE=inprocess) enqueued tickets.issue in payments' tx AND the
// consumer took the same order.paid from Kafka; both runners (the monolith's, the service's) and repeated
// direct runs on both pools → one job, one set of tickets, one tickets.issued.
func TestDualModeNoDuplicate(t *testing.T) {
	e := startKafkaEnv(t)
	s := snapshot()
	b, err := protojson.Marshal(s)
	require.NoError(t, err)
	tx, err := e.owner.Begin(bg) // payments' transaction: search_path public, ticketing written qualified
	require.NoError(t, err)
	require.NoError(t, tickets.AcceptInProcess(bg, tx, b, tickets.Version{Src: "public", Seq: 10}, time.Now()))
	require.NoError(t, tx.Commit(bg))
	e.publish(t, "order.paid", s.OrderId, eventID(), 10, paidValue(t, s))
	// the stale counter is process-wide (other tests run in parallel): count this consumer's stale events,
	// the WARN that goes with every increment of dticket_ticketing_stale_order_event_total
	stale := &staleLog{}
	e.consumeLog(t, e.svc, slog.New(stale))
	require.Eventually(t, func() bool {
		return e.n(t, `SELECT count(*) FROM ticketing.inbox WHERE consumer = 'ticketing'`) == 1
	}, 30*time.Second, 50*time.Millisecond)
	require.Zero(t, stale.n.Load(), "the same order.paid from Kafka after the in-process path is a no-op, not stale")
	require.Equal(t, 1, e.n(t, `SELECT count(*) FROM ticketing.job WHERE dedupe_key = $1`, "tickets.issue:"+s.OrderId))

	inproc, svc := tickets.NewService(e.inproc, nil), tickets.NewService(e.svc, nil)
	inproc.Signer, svc.Signer = testkit.TicketSigner(t), testkit.TicketSigner(t)
	job := json.RawMessage(fmt.Sprintf(`{"orderId":%q}`, s.OrderId))
	errs := make(chan error, 8)
	for i := range 8 {
		go func() {
			if i%2 == 0 {
				errs <- inproc.HandleIssue(bg, job)
			} else {
				errs <- svc.HandleIssue(bg, job)
			}
		}()
	}
	for range 8 {
		require.NoError(t, <-errs)
	}
	e.runner(t, e.inproc)
	e.runner(t, e.svc)
	require.Eventually(t, func() bool {
		return e.n(t, `SELECT count(*) FROM ticketing.job WHERE dedupe_key = $1 AND done_at IS NOT NULL`, "tickets.issue:"+s.OrderId) == 1
	}, 10*time.Second, 50*time.Millisecond)
	require.Equal(t, 3, e.n(t, `SELECT count(*) FROM ticketing.ticket WHERE order_id = $1`, s.OrderId))
	require.Equal(t, 1, e.n(t, `SELECT count(*) FROM ticketing.outbox WHERE type = 'tickets.issued' AND key = $1`, s.OrderId))
	require.Equal(t, 1, e.n(t, `SELECT count(*) FROM ticketing.order_snapshot WHERE order_id = $1`, s.OrderId))
}

// The whole service path runs as svc_ticketing with search_path=ticketing: the consumer, the job and the
// relay read and write only ticketing's tables (any read of commerce, catalog or public would fail 42501).
func TestSnapshotHasNoCrossSchemaRead(t *testing.T) {
	e := startKafkaEnv(t)
	var user, path string
	require.NoError(t, e.svc.QueryRow(bg, `SELECT current_user, current_setting('search_path')`).Scan(&user, &path))
	require.Equal(t, []string{"svc_ticketing", "ticketing"}, []string{user, path})
	for _, q := range []string{`SELECT 1 FROM commerce.orders LIMIT 0`, `SELECT 1 FROM commerce.order_item LIMIT 0`,
		`SELECT 1 FROM commerce.ticket_type LIMIT 0`, `SELECT 1 FROM catalog.show LIMIT 0`, `SELECT 1 FROM public.outbox LIMIT 0`} {
		_, err := e.svc.Exec(bg, q)
		var pe *pgconn.PgError
		require.ErrorAs(t, err, &pe, q)
		require.Equal(t, "42501", pe.Code, q)
	}

	s := snapshot()
	e.publish(t, "order.paid", s.OrderId, eventID(), 10, paidValue(t, s))
	ctx, cancel := context.WithCancel(bg)
	done := make(chan struct{})
	go func() {
		_ = tickets.Run(ctx, tickets.RunOptions{Pool: e.svc, Brokers: []string{e.brokers}, Producer: e.prod, PollInterval: 50 * time.Millisecond,
			Signer: testkit.TicketSigner(t)})
		close(done)
	}()
	t.Cleanup(func() { cancel(); <-done })
	require.Eventually(t, func() bool {
		return e.n(t, `SELECT count(*) FROM ticketing.outbox WHERE type = 'tickets.issued' AND key = $1 AND published_at IS NOT NULL`, s.OrderId) == 1
	}, 30*time.Second, 100*time.Millisecond)
	require.Equal(t, 3, e.n(t, `SELECT count(*) FROM ticketing.ticket WHERE order_id = $1 AND event_id = $2 AND show_id = $3`,
		s.OrderId, s.EventId, s.ShowId))
	require.Equal(t, 0, e.n(t, `SELECT count(*) FROM ticketing.job WHERE last_error IS NOT NULL`), "no failed try (a cross-schema read would be one)")
	require.Equal(t, 0, e.n(t, `SELECT count(*) FROM commerce.job WHERE queue = 'tickets.issue'`),
		"the issue job is ticketing's own (ticketing.job), never commerce's")
}

func pgxCollect(p *pgxpool.Pool, dst *[]string, sql string, args ...any) error {
	rows, err := p.Query(bg, sql, args...)
	if err != nil {
		return err
	}
	*dst, err = pgx.CollectRows(rows, pgx.RowTo[string])
	return err
}

// staleLog counts the "not applied" WARNs of applyState (one per stale-counter increment).
type staleLog struct{ n atomic.Int64 }

func (h *staleLog) Enabled(context.Context, slog.Level) bool { return true }
func (h *staleLog) Handle(_ context.Context, r slog.Record) error {
	if r.Message == "ticketing: order event not applied to order_state" {
		h.n.Add(1)
	}
	return nil
}
func (h *staleLog) WithAttrs([]slog.Attr) slog.Handler { return h }
func (h *staleLog) WithGroup(string) slog.Handler      { return h }

// catalog.event.state on the event-state topic reaches ticketing.show_schedule through Run (group
// ticketing.show-schedule, the service's pool and the inprocess owner pool alike): the latest version wins, a
// redelivered older state changes nothing.
func TestRunProjectsShowSchedule(t *testing.T) {
	e := startKafkaEnv(t)
	for _, pool := range []*pgxpool.Pool{e.svc, e.inproc} {
		event, show := uuid.NewString(), uuid.NewString()
		at := time.Now().UTC().Truncate(time.Second).Add(72 * time.Hour)
		state := func(version int64, starts time.Time) kafkax.Message {
			b, err := protojson.Marshal(&eventsv1.EventState{EventId: event, Version: version, Status: "ON_SALE",
				Shows: []*eventsv1.ShowState{{ShowId: show, Status: "SCHEDULED", StartsAt: timestamppb.New(starts)}}})
			require.NoError(t, err)
			return kafkax.Message{Topic: tickets.TopicEventState, Key: event, Value: b,
				Headers: map[string]string{kafkax.HeaderEventID: eventID(), kafkax.HeaderEventType: tickets.EventStateType}}
		}
		require.NoError(t, e.prod.PublishSync(bg, []kafkax.Message{state(2, at.Add(-time.Hour)), state(3, at), state(1, at.Add(-48*time.Hour))}))
		ctx, cancel := context.WithCancel(bg)
		done := make(chan struct{})
		go func() {
			_ = tickets.Run(ctx, tickets.RunOptions{Pool: pool, Brokers: []string{e.brokers}, Producer: e.prod, PollInterval: 50 * time.Millisecond})
			close(done)
		}()
		require.Eventually(t, func() bool {
			return e.n(t, `SELECT count(*) FROM ticketing.show_schedule WHERE show_id = $1 AND version = 3`, show) == 1
		}, 30*time.Second, 100*time.Millisecond)
		var got time.Time
		require.NoError(t, e.owner.QueryRow(bg, `SELECT starts_at FROM ticketing.show_schedule WHERE show_id = $1`, show).Scan(&got))
		require.True(t, got.Equal(at), got)
		cancel()
		<-done
	}
}
