package controller

// Spec 06 §7.6: `order.paid` ENDS the paid admission (GO-API-106): its checkout slot is freed, so `active` keeps
// matching the number of people who may still create orders, and its token is revoked (rv:{jti} + admission
// revoked_at; the entry becomes USED_UP), so a buyer who paid joins the queue again to buy more. Only that jti:
// never rvc:{cid}, never a newer admission of the same customer. The driver is OrderSink (plan services-split
// Task 13), pushed one record at a time by adapters.KafkaOrderSource (consumer group waitingroom.orders, run by
// cmd/queue in every controller process; Kafka spreads the partitions). It also keeps the carried-buyer
// projection. (The poll of commerce.outbox, WR_ORDER_EVENTS=outbox, was removed with database-per-service,
// GO-API-147.)

import (
	"context"
	"log/slog"
	"time"

	"github.com/google/uuid"

	"github.com/dticket/backend/internal/wr/adapters"
	"github.com/dticket/backend/internal/wr/core"
	"github.com/dticket/backend/internal/wr/pg"
	"github.com/dticket/backend/internal/wr/store"
)

type orderSinkRepo interface {
	PaidReleases(ctx context.Context, customerID, jti string, occurredAt time.Time) ([]pg.PaidRelease, error)
	MarkPaid(ctx context.Context, ended, released []string) error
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

// OrderSink is the adapters.OrderEventSink of the waitingroom.orders consumer. order.paid with an admissionJti
// ends that admission in its session's queue; without one, the customer's admission in `main` only
// (pg.PaidReleases): release_active.lua (the non-leader Lua: rv:{jti}; and only while e:{cid}.jti is that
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
	rows := make([]paidRow, len(rel))
	for i, r := range rel {
		rows[i] = paidRow{QueueID: r.QueueID, CustomerJti: store.CustomerJti{CustomerID: r.CustomerID, Jti: r.Jti, TtlMs: r.TtlMs, End: r.End}}
	}
	ended, released, err := endPaid(ctx, s.d.Stores, s.log, rows)
	if err != nil {
		return err
	}
	if err := s.d.Repo.MarkPaid(ctx, ended, released); err != nil {
		return err
	}
	s.log.Info("order.paid: admissions ended, checkout slots released", "n", len(rel))
	return nil
}

// paidRow is one admission an order.paid reached, in its session's queue.
type paidRow struct {
	QueueID string
	store.CustomerJti
}

// endPaid is the Redis half shared by both paid paths: release_active.lua per queue (pipelined). An admission
// reached twice (by an event naming it and by a no-jti customer match) is ended. Returns the jtis for PG: ended
// (released + revoked) and released only (the no-jti match: the slot, never the token). A row in an invalid
// queue is logged and skipped in Redis (PG checks queue_id; never stall the consumer on a bad row) but still
// marked in PG.
func endPaid(ctx context.Context, stores *store.Registry, log *slog.Logger, rows []paidRow) (ended, released []string, err error) {
	idx := map[string]int{}
	var uniq []paidRow
	for _, r := range rows {
		if i, ok := idx[r.Jti]; ok {
			uniq[i].End = uniq[i].End || r.End
			continue
		}
		idx[r.Jti] = len(uniq)
		uniq = append(uniq, r)
	}
	byQueue := map[string][]store.CustomerJti{}
	var order []string
	for _, r := range uniq {
		if r.End {
			ended = append(ended, r.Jti)
		} else {
			released = append(released, r.Jti)
		}
		if !core.ValidQid(r.QueueID) {
			log.Error("order.paid: admission in an invalid queue; not released in Redis", "qid", r.QueueID)
			continue
		}
		if _, seen := byQueue[r.QueueID]; !seen {
			order = append(order, r.QueueID)
		}
		byQueue[r.QueueID] = append(byQueue[r.QueueID], r.CustomerJti)
	}
	for _, qid := range order {
		if _, err := stores.For(qid).ReleaseActiveMany(ctx, byQueue[qid]); err != nil {
			return nil, nil, err
		}
	}
	return ended, released, nil
}
