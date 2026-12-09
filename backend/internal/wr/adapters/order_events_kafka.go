package adapters

// Commerce's order events from Kafka (plan services-split Task 13): the consumer group waitingroom.orders reads
// dticket.commerce.order.v1 and pushes each record to an OrderEventSink (the controller's,
// internal/wr/controller.OrderSink): order.paid frees the admission it was bought under, and order.created /
// paid / cancelled / expired keep the carried-buyer projection. It replaced the poll of commerce.outbox
// (WR_ORDER_EVENTS=outbox, removed with database-per-service, GO-API-147): the relay publishes a
// late-committing row when it commits, so no overlap re-read is needed.

import (
	"context"
	"fmt"
	"log/slog"
	"time"

	"github.com/google/uuid"
	"google.golang.org/protobuf/encoding/protojson"

	eventsv1 "github.com/dticket/backend/gen/dticket/events/v1"
	"github.com/dticket/backend/internal/platform/kafkax"
)

// OrderPaid is the event type of a paid order.
const OrderPaid = "order.paid"

const (
	// OrderEventsGroup is the consumer group (DLQ after 5 tries: a lost order.paid degrades to the admission's
	// expiry, ≤ 900 s; replay with kafkatopics dlq-replay -group waitingroom.orders).
	OrderEventsGroup = "waitingroom.orders"
	// TopicOrder is commerce's order topic (key = order id).
	TopicOrder = "dticket.commerce.order.v1"
)

// Order event types the waiting room reads.
const (
	OrderCreated   = "order.created"
	OrderCancelled = "order.cancelled"
	OrderExpired   = "order.expired"
)

// OrderCreatedEvent is order.created as the carried projection needs it. Jti "" = no admission.
type OrderCreatedEvent struct {
	OrderID, CustomerID, EventID, Jti string
	HoldExpiresAt                     time.Time
}

// OrderPaidEvent is order.paid. Jti "" = no admission (the customer's admission in `main` is freed); CustomerID
// "" = not a uuid (nothing to free). OccurredAt is when commerce recorded it (dt-occurred-at).
type OrderPaidEvent struct {
	OrderID, CustomerID, EventID, Jti string
	OccurredAt                        time.Time
}

// OrderEventSink receives commerce's order events pushed by a source (KafkaOrderSource), one call per record,
// in per-order order. Each call must be idempotent (a redelivery or a DLQ replay calls it again); an error
// makes the source retry the record.
type OrderEventSink interface {
	OrderCreated(ctx context.Context, e OrderCreatedEvent) error
	OrderPaid(ctx context.Context, e OrderPaidEvent) error
	// OrderEnded: order.cancelled (status CANCELLED) or order.expired (EXPIRED).
	OrderEnded(ctx context.Context, orderID, status string) error
}

// KafkaOrderSource decodes the records of TopicOrder and pushes them to Sink.
type KafkaOrderSource struct {
	Sink OrderEventSink
	Log  *slog.Logger
	// Lookback is WR_ORDER_EVENTS_LOOKBACK: the group's first start (no committed offsets) reads the records of
	// the last Lookback only, not the topic's 7 days (a backlog of old order.paid would hold the live releases
	// back). It must exceed the hold TTL (10 min), so the carried projection still sees the order.created of every
	// live hold. 0 = DefaultOrderEventsLookback; committed offsets always win.
	Lookback time.Duration
}

// DefaultOrderEventsLookback is the default Lookback (hold TTL 10 min + margin).
const DefaultOrderEventsLookback = 30 * time.Minute

// Config is the kafkax consumer of the group.
func (k *KafkaOrderSource) Config(brokers []string) kafkax.ConsumerConfig {
	lb := k.Lookback
	if lb <= 0 {
		lb = DefaultOrderEventsLookback
	}
	return kafkax.ConsumerConfig{Brokers: brokers, Group: OrderEventsGroup, Topics: []string{TopicOrder}, DLQ: true,
		Handle: k.Handle, Log: k.log(), StartLookback: lb}
}

func (k *KafkaOrderSource) log() *slog.Logger {
	if k.Log != nil {
		return k.Log
	}
	return slog.Default()
}

var orderUnmarshal = protojson.UnmarshalOptions{DiscardUnknown: true}

func validUUID(s string) bool { _, err := uuid.Parse(s); return err == nil && len(s) == 36 }

// uuidOrEmpty is s when it is a uuid (lower case), else "".
func uuidOrEmpty(s string) string {
	u, err := uuid.Parse(s)
	if err != nil || len(s) != 36 {
		return ""
	}
	return u.String()
}

// Handle pushes one record (kafkax.ConsumerConfig.Handle). A record whose key is not an order id, or whose value
// does not decode, is kafkax.ErrPermanent (straight to the DLQ).
func (k *KafkaOrderSource) Handle(ctx context.Context, r kafkax.Record) error {
	typ := r.EventType()
	switch typ {
	case OrderCreated, OrderPaid, OrderCancelled, OrderExpired:
	default:
		return nil
	}
	if !validUUID(r.Key) {
		return fmt.Errorf("waitingroom: %s key %q is not an order id: %w", typ, r.Key, kafkax.ErrPermanent)
	}
	orderID := uuidOrEmpty(r.Key)
	switch typ {
	case OrderCreated:
		var m eventsv1.OrderCreated
		if err := orderUnmarshal.Unmarshal(r.Value, &m); err != nil {
			return fmt.Errorf("waitingroom: decode order.created (event %s): %v: %w", r.EventID(), err, kafkax.ErrPermanent)
		}
		ev := uuidOrEmpty(m.GetEventId())
		if ev == "" || m.GetHoldExpiresAt() == nil {
			// written before the payload carried them (plan Task 13): such an order is not counted as carried
			k.log().Debug("waitingroom: order.created without event / hold expiry, not projected", "orderId", orderID)
			return nil
		}
		return k.Sink.OrderCreated(ctx, OrderCreatedEvent{OrderID: orderID, CustomerID: uuidOrEmpty(m.GetCustomerId()),
			EventID: ev, Jti: uuidOrEmpty(m.GetAdmissionJti()), HoldExpiresAt: m.GetHoldExpiresAt().AsTime()})
	case OrderPaid:
		var m eventsv1.OrderPaid
		if err := orderUnmarshal.Unmarshal(r.Value, &m); err != nil {
			return fmt.Errorf("waitingroom: decode order.paid (event %s): %v: %w", r.EventID(), err, kafkax.ErrPermanent)
		}
		return k.Sink.OrderPaid(ctx, OrderPaidEvent{OrderID: orderID, CustomerID: uuidOrEmpty(m.GetCustomerId()),
			EventID: uuidOrEmpty(m.GetEventId()), Jti: uuidOrEmpty(m.GetAdmissionJti()), OccurredAt: occurredAt(r)})
	case OrderCancelled:
		return k.Sink.OrderEnded(ctx, orderID, "CANCELLED")
	default:
		return k.Sink.OrderEnded(ctx, orderID, "EXPIRED")
	}
}

// occurredAt is dt-occurred-at, else the record's timestamp, else now.
func occurredAt(r kafkax.Record) time.Time {
	if t, err := time.Parse(time.RFC3339Nano, r.Headers[kafkax.HeaderOccurredAt]); err == nil {
		return t
	}
	if !r.Timestamp.IsZero() {
		return r.Timestamp
	}
	return time.Now()
}
