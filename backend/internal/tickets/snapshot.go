package tickets

import (
	"context"
	"errors"
	"fmt"
	"time"

	"github.com/jackc/pgx/v5"
	"google.golang.org/protobuf/encoding/protojson"

	eventsv1 "github.com/dticket/backend/gen/dticket/events/v1"
	"github.com/dticket/backend/internal/jobs"
)

// Schema is the PG schema of ticketing (tables ticket, order_snapshot, order_state and its own outbox, inbox,
// job, periodic_lease). The service's pool reaches it through its search_path; the monolith in
// TICKETING_MODE=inprocess writes it schema-qualified from its own (public) transactions.
const Schema = "ticketing"

// Order statuses ticketing keeps in order_state, from the order.* events (the commerce order_status values).
const (
	StatusPaid              = "PAID"
	StatusFulfilled         = "FULFILLED"
	StatusRefunded          = "REFUNDED"
	StatusPartiallyRefunded = "PARTIALLY_REFUNDED"
	StatusCancelled         = "CANCELLED"
	StatusExpired           = "EXPIRED"
)

// stateOf maps an order event to the status it leaves the order in. Other order.* types (order.created,
// order.late_payment_refunded: the order keeps its status) do not change order_state.
var stateOf = map[string]string{
	"order.paid":               StatusPaid,
	"order.refunded":           StatusRefunded,
	"order.partially_refunded": StatusPartiallyRefunded,
	"order.cancelled":          StatusCancelled,
	"order.expired":            StatusExpired,
}

// issuable: HandleIssue issues the tickets of an order in this status only.
func issuable(status string) bool { return status == StatusPaid || status == StatusFulfilled }

var unmarshal = protojson.UnmarshalOptions{DiscardUnknown: true}

// table is name in schema ("" = through the search_path).
func table(schema, name string) string {
	if schema == "" {
		return name
	}
	return pgx.Identifier{schema, name}.Sanitize()
}

// acceptPaid records a paid order in tx: its snapshot (once: order.paid is written once per order, and
// every copy carries the same snapshot), its order_state PAID at seq, and the tickets.issue job (dedupe
// "tickets.issue:{orderId}"). Every step is idempotent, so the consumer and the in-process path can both run
// it for one order: one snapshot, one job, one set of tickets.
func acceptPaid(ctx context.Context, tx pgx.Tx, schema string, snap *eventsv1.OrderSnapshot, seq int64, now time.Time) error {
	if snap.GetOrderId() == "" {
		return errors.New("tickets: snapshot without orderId")
	}
	b, err := protojson.Marshal(snap)
	if err != nil {
		return fmt.Errorf("tickets: snapshot: %w", err)
	}
	if _, err := tx.Exec(ctx, `INSERT INTO `+table(schema, "order_snapshot")+` (order_id, payload) VALUES ($1, $2)
        ON CONFLICT (order_id) DO NOTHING`, snap.GetOrderId(), string(b)); err != nil {
		return err
	}
	if err := applyState(ctx, tx, schema, snap.GetOrderId(), StatusPaid, seq); err != nil {
		return err
	}
	return jobs.EnqueueIn(ctx, tx, schema, QueueIssue, QueueIssue+":"+snap.GetOrderId(), issueJob{OrderID: snap.GetOrderId()}, now)
}

// applyState sets the order's status from an order event of outbox seq seq, unless a record of a higher or
// equal seq was applied already (a duplicate or a DLQ replay never moves the state back). seq 0 (a record
// without dt-seq) only creates the row.
func applyState(ctx context.Context, tx pgx.Tx, schema, orderID, status string, seq int64) error {
	_, err := tx.Exec(ctx, `INSERT INTO `+table(schema, "order_state")+` AS s (order_id, status, version_seq) VALUES ($1, $2, $3)
        ON CONFLICT (order_id) DO UPDATE SET status = EXCLUDED.status, version_seq = EXCLUDED.version_seq, updated_at = now()
        WHERE s.version_seq < EXCLUDED.version_seq`, orderID, status, seq)
	return err
}

// AcceptInProcess is the TICKETING_MODE=inprocess path, run by payments in the transaction that makes the
// order PAID (the owner role, so the ticketing tables are written schema-qualified): snapshot is the
// order.paid snapshot (its JSON), seq the outbox seq of that order.paid. The tickets.issue job then runs in
// the monolith's ticketing runner without waiting for Kafka. The ticketing consumer applies the same
// order.paid later (a no-op).
func AcceptInProcess(ctx context.Context, tx pgx.Tx, snapshot []byte, seq int64, now time.Time) error {
	var snap eventsv1.OrderSnapshot
	if err := unmarshal.Unmarshal(snapshot, &snap); err != nil {
		return fmt.Errorf("tickets: in-process snapshot: %w", err)
	}
	return acceptPaid(ctx, tx, Schema, &snap, seq, now)
}
