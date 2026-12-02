package controller

// Spec 06 §7.6: `order.paid` ENDS the paid admission (GO-API-106): its checkout slot is freed, so `active` keeps
// matching the number of people who may still create orders, and its token is revoked (rv:{jti} + admission
// revoked_at; the entry becomes USED_UP), so a buyer who paid joins the queue again to buy more. Only that jti:
// never rvc:{cid}, never a newer admission of the same customer. Two drivers (WR_ORDER_EVENTS):
//   - kafka (the default, plan services-split Task 13): OrderSink, pushed one record at a time by
//     adapters.KafkaOrderSource (consumer group waitingroom.orders, run by cmd/queue in every controller
//     process; Kafka spreads the partitions). It also keeps the carried-buyer projection.
//   - outbox (the rollback): OrderConsumer polls commerce.outbox (adapters.PgOutboxSource) with a cursor, once
//     per process, inside the `main` controller role and only while that role leads; one cursor serves every
//     queue (each admission is released in its session's queue).

import (
	"context"
	"fmt"
	"log/slog"
	"sync"
	"time"

	"github.com/google/uuid"

	"github.com/dticket/backend/internal/wr/adapters"
	"github.com/dticket/backend/internal/wr/core"
	"github.com/dticket/backend/internal/wr/pg"
	"github.com/dticket/backend/internal/wr/store"
)

// OrderConsumerName is ORDER_CONSUMER (waiting_room_outbox_cursor.consumer).
const OrderConsumerName = "waiting-room"

const (
	orderPollInterval = 500 * time.Millisecond
	orderBatch        = 500
)

type orderRepo interface {
	OutboxCursor(ctx context.Context, consumer string) (*pg.OutboxCursor, error)
	MarkReleasedAndAdvance(ctx context.Context, jtis []string, consumer string, cursor *pg.OutboxCursor) error
}

type OrderConsumerDeps struct {
	// Stores: the Store of each queue; a release goes to the queue of the admission's session.
	Stores *store.Registry
	Repo   orderRepo
	Source adapters.OrderEventSource
	// IsLeader: polls only while this says true (the main role's Controller.IsLeader).
	IsLeader func() bool
	Logger   *slog.Logger
	// PollInterval 0 = 500 ms.
	PollInterval time.Duration
}

// OrderConsumer: each batch is the live admissions that `order.paid` rows paid for (PgOutboxSource: new
// rows + a 30 s overlap re-read for late commits) → end them in Redis (release_active.lua, non-leader: rv:{jti};
// and only while e:{cid}.jti is that jti: ZREM from `active`, ADMITTED → USED_UP); then ONE PG transaction marks
// them released + revoked and advances the cursor.
// A failure before the commit replays the batch; both halves are idempotent, so each event takes effect once.
type OrderConsumer struct {
	d   OrderConsumerDeps
	log *slog.Logger

	mu       sync.Mutex
	stopLoop context.CancelFunc
	hardStop context.CancelFunc
	done     chan struct{}
}

func NewOrderConsumer(d OrderConsumerDeps) *OrderConsumer {
	o := &OrderConsumer{d: d, log: d.Logger}
	if o.log == nil {
		o.log = slog.New(slog.DiscardHandler)
	}
	if o.d.PollInterval <= 0 {
		o.d.PollInterval = orderPollInterval
	}
	return o
}

// Start polls in a background goroutine; a second Start while running is a no-op.
func (o *OrderConsumer) Start(ctx context.Context) {
	o.mu.Lock()
	defer o.mu.Unlock()
	if o.stopLoop != nil {
		return
	}
	sched, stopLoop := context.WithCancel(ctx)
	io, hardStop := context.WithCancel(context.WithoutCancel(ctx))
	o.stopLoop, o.hardStop, o.done = stopLoop, hardStop, make(chan struct{})
	go o.loop(sched, io, o.done)
}

// Stop waits for the in-flight poll; when ctx is done first, the poll's I/O is cancelled.
func (o *OrderConsumer) Stop(ctx context.Context) error {
	o.mu.Lock()
	stopLoop, hardStop, done := o.stopLoop, o.hardStop, o.done
	o.stopLoop, o.hardStop, o.done = nil, nil, nil
	o.mu.Unlock()
	if stopLoop == nil {
		return nil
	}
	stopLoop()
	defer hardStop()
	select {
	case <-done:
		return nil
	case <-ctx.Done():
		return fmt.Errorf("order consumer stop: %w", ctx.Err())
	}
}

func (o *OrderConsumer) loop(sched, io context.Context, done chan struct{}) {
	defer close(done)
	for sched.Err() == nil {
		full := false
		if o.d.IsLeader() {
			n, err := o.PollOnce(io)
			if err != nil {
				o.log.Warn("order consumer: poll failed; retrying", "err", err)
			}
			full = n >= orderBatch
		}
		if full {
			continue
		}
		t := time.NewTimer(o.d.PollInterval)
		select {
		case <-sched.Done():
			t.Stop()
			return
		case <-t.C:
		}
	}
}

// PollOnce is one batch: a set-based query (new events after the cursor + the overlap re-read, joined with
// the unreleased admissions of every non-ENDED session), a pipelined release_active.lua per queue, then one PG
// transaction for released_at + revoked_at + cursor. Returns the number of new events consumed (the cursor moved past them).
func (o *OrderConsumer) PollOnce(ctx context.Context) (int, error) {
	cur, err := o.d.Repo.OutboxCursor(ctx, OrderConsumerName)
	if err != nil {
		return 0, err
	}
	var ec *adapters.OrderEventCursor
	if cur != nil {
		ec = &adapters.OrderEventCursor{ID: cur.ID, CreatedAt: cur.CreatedAt}
	}
	b, err := o.d.Source.PollPaid(ctx, ec, orderBatch)
	if err != nil {
		return 0, err
	}
	if len(b.Releases) == 0 && b.Last == nil {
		return 0, nil
	}
	byQueue := map[string][]store.CustomerJti{}
	var order []string
	jtis := make([]string, len(b.Releases))
	for i, r := range b.Releases {
		if _, seen := byQueue[r.QueueID]; !seen {
			order = append(order, r.QueueID)
		}
		byQueue[r.QueueID] = append(byQueue[r.QueueID], store.CustomerJti{CustomerID: r.CustomerID, Jti: r.Jti, TtlMs: r.TtlMs})
		jtis[i] = r.Jti
	}
	for _, qid := range order {
		if !core.ValidQid(qid) { // PG checks queue_id; never stall the cursor on a bad row
			o.log.Error("order consumer: admission in an invalid queue; not released in Redis", "qid", qid, "n", len(byQueue[qid]))
			continue
		}
		if _, err := o.d.Stores.For(qid).ReleaseActiveMany(ctx, byQueue[qid]); err != nil {
			return 0, err
		}
	}
	var last *pg.OutboxCursor
	if b.Last != nil {
		last = &pg.OutboxCursor{ID: b.Last.ID, CreatedAt: b.Last.CreatedAt}
	}
	if err := o.d.Repo.MarkReleasedAndAdvance(ctx, jtis, OrderConsumerName, last); err != nil {
		return 0, err
	}
	if len(b.Releases) > 0 {
		o.log.Info("order.paid: admissions ended, checkout slots released", "n", len(b.Releases))
	}
	return b.Count, nil
}

// OrderEvents is WR_ORDER_EVENTS: where the waiting room gets commerce's order events.
type OrderEvents string

const (
	// OrderEventsKafka (the default; the zero value): the consumer group waitingroom.orders (OrderSink).
	OrderEventsKafka OrderEvents = "kafka"
	// OrderEventsOutbox (the rollback): OrderConsumer polls commerce.outbox; CarriedOrders joins commerce's tables
	// (needs ops/grant-commerce-outbox-to-wr.sql for svc_waitingroom).
	OrderEventsOutbox OrderEvents = "outbox"
)

// Outbox reports whether e is the outbox rollback (anything else, the zero value too, is kafka).
func (e OrderEvents) Outbox() bool { return e == OrderEventsOutbox }

type orderSinkRepo interface {
	PaidReleases(ctx context.Context, customerID, jti string, occurredAt time.Time) ([]pg.PaidRelease, error)
	MarkReleasedAndAdvance(ctx context.Context, jtis []string, consumer string, cursor *pg.OutboxCursor) error
	ApplyCarriedCreated(ctx context.Context, c pg.CarriedCreated) error
	ApplyCarriedEnded(ctx context.Context, orderID, eventID, status string) error
}

// OrderSinkDeps builds an OrderSink.
type OrderSinkDeps struct {
	// Stores: the Store of each queue; a release goes to the queue of the admission's session.
	Stores *store.Registry
	Repo   orderSinkRepo
	Logger *slog.Logger
}

// OrderSink is the adapters.OrderEventSink of WR_ORDER_EVENTS=kafka. order.paid with an admissionJti ends that
// admission in its session's queue; without one, the customer's admission in `main` only (PgOutboxSource's
// match, pg.PaidReleases): release_active.lua (the non-leader Lua: rv:{jti}; and only while e:{cid}.jti is that
// jti: ZREM from `active`, ADMITTED → USED_UP), then released_at + revoked_at in PG (no cursor: Kafka's
// committed offset is the cursor). Then, and for order.created /
// cancelled / expired, the carried-buyer projection. Every step is idempotent, so a redelivered record is
// harmless; a failure makes the consumer retry the record (5 tries, then the DLQ).
type OrderSink struct {
	d   OrderSinkDeps
	log *slog.Logger
}

func NewOrderSink(d OrderSinkDeps) *OrderSink {
	s := &OrderSink{d: d, log: d.Logger}
	if s.log == nil {
		s.log = slog.New(slog.DiscardHandler)
	}
	return s
}

func (s *OrderSink) OrderCreated(ctx context.Context, e adapters.OrderCreatedEvent) error {
	return s.d.Repo.ApplyCarriedCreated(ctx, pg.CarriedCreated{OrderID: e.OrderID, EventID: e.EventID, Jti: e.Jti,
		HoldExpiresAt: e.HoldExpiresAt})
}

func (s *OrderSink) OrderEnded(ctx context.Context, orderID, status string) error {
	return s.d.Repo.ApplyCarriedEnded(ctx, orderID, "", status)
}

func (s *OrderSink) OrderPaid(ctx context.Context, e adapters.OrderPaidEvent) error {
	if _, err := uuid.Parse(e.CustomerID); err == nil {
		rel, err := s.d.Repo.PaidReleases(ctx, e.CustomerID, e.Jti, e.OccurredAt)
		if err != nil {
			return err
		}
		if err := s.release(ctx, rel); err != nil {
			return err
		}
	}
	return s.d.Repo.ApplyCarriedEnded(ctx, e.OrderID, e.EventID, "PAID")
}

func (s *OrderSink) release(ctx context.Context, rel []pg.PaidRelease) error {
	if len(rel) == 0 {
		return nil
	}
	byQueue := map[string][]store.CustomerJti{}
	jtis := make([]string, 0, len(rel))
	for _, r := range rel {
		jtis = append(jtis, r.Jti)
		if !core.ValidQid(r.QueueID) {
			s.log.Error("order.paid: admission in an invalid queue; not released in Redis", "qid", r.QueueID)
			continue
		}
		byQueue[r.QueueID] = append(byQueue[r.QueueID], store.CustomerJti{CustomerID: r.CustomerID, Jti: r.Jti, TtlMs: r.TtlMs})
	}
	for qid, rows := range byQueue {
		if _, err := s.d.Stores.For(qid).ReleaseActiveMany(ctx, rows); err != nil {
			return err
		}
	}
	if err := s.d.Repo.MarkReleasedAndAdvance(ctx, jtis, OrderConsumerName, nil); err != nil {
		return err
	}
	s.log.Info("order.paid: admissions ended, checkout slots released", "n", len(rel))
	return nil
}
