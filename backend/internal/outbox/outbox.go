// Package outbox writes domain events into the outbox table inside the caller's business tx. The relay
// (internal/platform/outboxrelay) publishes them to Kafka after commit; nothing here talks to Kafka.
package outbox

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"go.opentelemetry.io/otel/propagation"

	"github.com/dticket/backend/internal/platform/kafkax"
	"github.com/dticket/backend/internal/platform/tracing"
)

// Add inserts one outbox row (UUIDv7 id, the record's dt-event-id) in tx. key is the Kafka record key: the
// aggregate id of the event's topic (orderId for order.* / refund.* / payment.*, eventId for catalog.*,
// customerId, queueId). Consumers read payload keys such as customerId.
//
// Per-key order: call Add only after the transaction holds the aggregate's row lock (orders.LockOrder,
// catalogadmin.lockEvent, or an UPDATE of the row; TestOutboxAddAfterLock checks every call site). Then
// two transactions of one key take their seq in commit order, and the relay publishes in seq order.
//
// created_at is clock_timestamp() (the insert, not the transaction start): it is the record's
// dt-occurred-at. traceparent is the trace context of ctx, so consumers continue the business trace.
func Add(ctx context.Context, tx pgx.Tx, aggregate, key, typ string, payload any) error {
	_, err := AddID(ctx, tx, aggregate, key, typ, payload)
	return err
}

// AddID is Add returning the row's id.
func AddID(ctx context.Context, tx pgx.Tx, aggregate, key, typ string, payload any) (string, error) {
	return addID(ctx, tx, aggregate, key, typ, payload, nil)
}

// AddWith is Add with Kafka headers for the record: the relay copies them after its own envelope headers
// (which always win). Only kafkax.OutboxHeaderAllowed names with a non-empty value are accepted; anything
// else is an error and nothing is inserted. nil or empty headers write NULL, exactly like Add. The lock rule
// of Add applies (TestOutboxAddAfterLock scans AddWith call sites too).
func AddWith(ctx context.Context, tx pgx.Tx, aggregate, key, typ string, payload any, headers map[string]string) error {
	_, err := addID(ctx, tx, aggregate, key, typ, payload, headers)
	return err
}

func addID(ctx context.Context, tx pgx.Tx, aggregate, key, typ string, payload any, headers map[string]string) (string, error) {
	var hjson *string
	if len(headers) > 0 {
		for k, v := range headers {
			if !kafkax.OutboxHeaderAllowed(k) {
				return "", fmt.Errorf("outbox: header %q is not allowed on %s", k, typ)
			}
			if v == "" {
				return "", fmt.Errorf("outbox: empty value of header %q on %s", k, typ)
			}
		}
		hb, err := json.Marshal(headers)
		if err != nil {
			return "", fmt.Errorf("outbox headers marshal: %w", err)
		}
		hs := string(hb)
		hjson = &hs
	}
	if key == "" {
		return "", errors.New("outbox: empty key for " + typ)
	}
	b, err := json.Marshal(payload)
	if err != nil {
		return "", fmt.Errorf("outbox marshal: %w", err)
	}
	id, err := uuid.NewV7()
	if err != nil {
		return "", err
	}
	if hjson == nil {
		// Add / AddID: the statement that existed before the headers column, so it also runs on a database
		// without it (cmd/migrate's legacy monolith mode writes outbox rows through Add).
		_, err = tx.Exec(ctx, `INSERT INTO outbox (id, aggregate, key, type, payload, traceparent, created_at)
      VALUES ($1, $2, $3, $4, $5, $6, clock_timestamp())`, id, aggregate, key, typ, string(b), traceParent(ctx))
	} else {
		_, err = tx.Exec(ctx, `INSERT INTO outbox (id, aggregate, key, type, payload, traceparent, created_at, headers)
      VALUES ($1, $2, $3, $4, $5, $6, clock_timestamp(), $7::jsonb)`, id, aggregate, key, typ, string(b), traceParent(ctx), *hjson)
	}
	return id.String(), err
}

// traceParent is the W3C traceparent of ctx's span, nil without a valid span.
func traceParent(ctx context.Context) *string {
	c := propagation.MapCarrier{}
	tracing.Propagator().Inject(ctx, c)
	if tp := c.Get("traceparent"); tp != "" {
		return &tp
	}
	return nil
}
