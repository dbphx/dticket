package tickets

import (
	"context"
	"fmt"
	"log/slog"
	"strconv"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"

	eventsv1 "github.com/dticket/backend/gen/dticket/events/v1"
	"github.com/dticket/backend/internal/platform/kafkax"
)

// ConsumerGroup is the consumer group (and inbox consumer) of ticketing on dticket.commerce.order.v1.
const ConsumerGroup = "ticketing"

// TopicOrder is the topic the consumer reads (key = orderId: every event of an order on one partition, in
// commit order).
const TopicOrder = "dticket.commerce.order.v1"

// Consumer applies the order events to ticketing (plan services-split, Consumer groups "ticketing"):
// order.paid → order_snapshot + order_state PAID + the tickets.issue job; order.refunded,
// order.partially_refunded, order.cancelled, order.expired → order_state; order.refunded and
// order.partially_refunded also void the tickets of their orderItemIds (none on order.refunded = all), as
// SHOW_CANCELLED for refund kind SALE_CANCELLED, else REFUND (VoidOrderTickets, same tx, after the
// order_state lock). One PG transaction per record
// with the inbox row (dedupe on dt-event-id), so a redelivery changes nothing; order_state only moves
// forward (applyState: dt-seq within one dt-seq-src, by meaning across sources), so a replayed old record
// never undoes a later refund, and an event not applied is logged and counted.
type Consumer struct {
	pool *pgxpool.Pool
	log  *slog.Logger
	now  func() time.Time
}

// NewConsumer builds the handler on pool (search_path = the ticketing schema).
func NewConsumer(pool *pgxpool.Pool, log *slog.Logger) *Consumer {
	if log == nil {
		log = slog.Default()
	}
	return &Consumer{pool: pool, log: log, now: time.Now}
}

// Config is the kafkax consumer of the group: DLQ after MaxTries (alert P1: an order.paid in the DLQ is
// missing tickets; replay with kafkatopics dlq-replay -group ticketing).
func (c *Consumer) Config(brokers []string) kafkax.ConsumerConfig {
	return kafkax.ConsumerConfig{Brokers: brokers, Group: ConsumerGroup, Topics: []string{TopicOrder}, DLQ: true,
		Handle: c.Handle, Log: c.log}
}

// Handle applies one record (kafkax.ConsumerConfig.Handle). A key that is not an order id, or an order.paid
// payload that does not decode, is kafkax.ErrPermanent (straight to the DLQ). A refund whose payload does not
// decode or names a non-uuid item still moves order_state; only its void is skipped (logged alert=P1).
func (c *Consumer) Handle(ctx context.Context, r kafkax.Record) error {
	typ := r.EventType()
	status, ok := stateOf[typ]
	if !ok {
		return nil // order.created, order.late_payment_refunded: nothing for ticketing
	}
	if _, err := uuid.Parse(r.Key); err != nil {
		return fmt.Errorf("ticketing: %s key %q is not an order id: %w", typ, r.Key, kafkax.ErrPermanent)
	}
	// absent (a record of an older relay): seq 0, src "": ordered by meaning (applyState)
	seq, _ := strconv.ParseInt(r.Headers[kafkax.HeaderSeq], 10, 64)
	v := Version{Src: r.Headers[kafkax.HeaderSeqSrc], Seq: seq}
	var paid eventsv1.OrderPaid
	var refunded eventsv1.OrderRefunded
	var voidItems []uuid.UUID // nil = every ticket of the order
	refund := status == StatusRefunded || status == StatusPartiallyRefunded
	skipVoid := "" // why the tickets of this refund are not voided ("" = they are)
	if refund {
		if err := unmarshal.Unmarshal(r.Value, &refunded); err != nil {
			// the refund happened (the event type says so): order_state still moves, so no issue follows;
			// which tickets to void is unknown, so none is (alert: void by hand)
			skipVoid = "payload does not decode: " + err.Error()
		}
		if skipVoid == "" && (len(refunded.GetOrderItemIds()) > 0 || status == StatusPartiallyRefunded) {
			voidItems = make([]uuid.UUID, 0, len(refunded.GetOrderItemIds()))
			for _, s := range refunded.GetOrderItemIds() {
				id, err := uuid.Parse(s)
				if err != nil {
					skipVoid = fmt.Sprintf("item id %q is not a uuid", s)
					break
				}
				voidItems = append(voidItems, id)
			}
		}
		if skipVoid != "" {
			c.log.Error("ticketing: refund applied to order_state but its tickets not voided; void them by hand", "alert", "P1",
				"type", typ, "orderId", r.Key, "event_id", r.EventID(), "reason", skipVoid)
		} else if status == StatusPartiallyRefunded && len(voidItems) == 0 {
			// an older commerce: the event does not say which items were refunded, so no ticket is voided
			c.log.Warn("ticketing: order.partially_refunded without item ids, no ticket voided", "orderId", r.Key, "event_id", r.EventID())
		}
	}
	if typ == "order.paid" {
		if err := unmarshal.Unmarshal(r.Value, &paid); err != nil {
			return fmt.Errorf("ticketing: decode order.paid (event %s): %v: %w", r.EventID(), err, kafkax.ErrPermanent)
		}
		if paid.GetSnapshot() == nil {
			// written by an api older than the ticketing extraction: that api queued tickets.issue in its own
			// job table, and the api's legacy adoption moves that job here with a snapshot it builds
			c.log.Warn("ticketing: order.paid without snapshot, left to the legacy job", "orderId", r.Key, "event_id", r.EventID())
			return nil
		}
		if paid.GetSnapshot().GetOrderId() != r.Key {
			return fmt.Errorf("ticketing: order.paid snapshot of another order (event %s): %w", r.EventID(), kafkax.ErrPermanent)
		}
	}
	return pgx.BeginFunc(ctx, c.pool, func(tx pgx.Tx) error {
		fresh, err := kafkax.Inbox(ctx, tx, ConsumerGroup, r.EventID())
		if err != nil || !fresh {
			return err
		}
		if typ == "order.paid" {
			return acceptPaid(ctx, tx, "", paid.GetSnapshot(), v, c.now(), c.log)
		}
		if _, err = applyState(ctx, tx, "", r.Key, status, v, c.log); err != nil || !refund || skipVoid != "" {
			return err
		}
		// a refund always voids its tickets, whether or not it moved order_state (a refund is never undone;
		// the inbox row above makes a redelivery a no-op, and a replay finds them VOID)
		_, err = voidTickets(ctx, tx, c.log, uuid.MustParse(r.Key), voidItems, voidReasonOf(refunded.GetRefundKind()))
		return err
	})
}
