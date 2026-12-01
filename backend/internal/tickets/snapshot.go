package tickets

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"sync"
	"sync/atomic"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
	"google.golang.org/protobuf/encoding/protojson"

	eventsv1 "github.com/dticket/backend/gen/dticket/events/v1"
	"github.com/dticket/backend/internal/jobs"
	"github.com/dticket/backend/internal/platform/metrics"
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

// Version is where an order event comes from: the outbox schema of its writer (dt-seq-src) and its seq there
// (dt-seq). Seqs compare only within one source: each schema has its own outbox_seq, so across sources (the
// commerce outbox after Task 12, or two writers during a rollout) or without headers (an older relay) the
// events are ordered by what they mean instead (stateWins).
type Version struct {
	Src string
	Seq int64
}

// staleTotal counts order events applyState ignored (dticket_ticketing_stale_order_event_total).
var (
	staleTotal  atomic.Int64
	metricsOnce sync.Once
)

func registerMetrics() {
	metricsOnce.Do(func() {
		metrics.CounterFunc("dticket_ticketing_stale_order_event_total",
			"Order events ticketing did not apply to order_state: older than the one applied (same source), or a step back from a final state.",
			func() float64 { return float64(staleTotal.Load()) })
	})
}

// StaleEvents is the value of dticket_ticketing_stale_order_event_total (tests).
func StaleEvents() int64 { return staleTotal.Load() }

// stateWins: may an event of status next replace cur when their seqs cannot be compared? A final state
// (REFUNDED, CANCELLED) stays; PARTIALLY_REFUNDED moves only to REFUNDED / CANCELLED; PAID / FULFILLED move
// to a refund or cancel but never back to EXPIRED; EXPIRED moves to anything (PAID: a late payment).
func stateWins(cur, next string) bool {
	switch cur {
	case StatusRefunded, StatusCancelled:
		return false
	case StatusPartiallyRefunded:
		return next == StatusRefunded || next == StatusCancelled
	case StatusPaid, StatusFulfilled:
		return next != StatusExpired
	}
	return true
}

// acceptPaid records a paid order in tx: its snapshot (once: order.paid is written once per order, and
// every copy carries the same snapshot), its order_state PAID at v, and the tickets.issue job (dedupe
// "tickets.issue:{orderId}"). Every step is idempotent, so the consumer and the in-process path can both run
// it for one order: one snapshot, one job, one set of tickets.
func acceptPaid(ctx context.Context, tx pgx.Tx, schema string, snap *eventsv1.OrderSnapshot, v Version, now time.Time, log *slog.Logger) error {
	if snap.GetOrderId() == "" {
		return errors.New("tickets: snapshot without orderId")
	}
	// state first: an order.paid that does not leave the order issuable (a DLQ replay after the refund, kept
	// as a tombstone forever) writes no snapshot (PII) and queues no job
	state, err := applyState(ctx, tx, schema, snap.GetOrderId(), StatusPaid, v, log)
	if err != nil || !issuable(state) {
		return err
	}
	b, err := protojson.Marshal(snap)
	if err != nil {
		return fmt.Errorf("tickets: snapshot: %w", err)
	}
	if _, err := tx.Exec(ctx, `INSERT INTO `+table(schema, "order_snapshot")+` (order_id, payload) VALUES ($1, $2)
        ON CONFLICT (order_id) DO NOTHING`, snap.GetOrderId(), string(b)); err != nil {
		return err
	}
	return jobs.EnqueueIn(ctx, tx, schema, QueueIssue, QueueIssue+":"+snap.GetOrderId(), issueJob{OrderID: snap.GetOrderId()}, now)
}

// applyState sets the order's status from an order event of version v, under the row lock:
//   - no row: created (except by order.expired: an expired order that ticketing never saw paid needs none);
//   - same source as the stored version, both with a seq: applied only when v.Seq is higher (a duplicate or
//     a DLQ replay never moves the state back);
//   - another source, or a seq missing on either side: applied when stateWins (a refund or cancel after
//     PAID always lands; REFUNDED / CANCELLED never go back to PAID), logged.
//
// The same event again (same source, seq and status: the in-process path and the consumer both apply one
// order.paid, a duplicate publish) is a no-op, not counted. Any other event not applied is logged at WARN
// and counted (dticket_ticketing_stale_order_event_total): the caller has a fresh inbox row, so it is a real
// event that lost, never silently. state is the order's status afterwards ("" = no row).
func applyState(ctx context.Context, tx pgx.Tx, schema, orderID, status string, v Version, log *slog.Logger) (state string, err error) {
	registerMetrics()
	if log == nil {
		log = slog.Default()
	}
	t := table(schema, "order_state")
	if status != StatusExpired {
		tag, err := tx.Exec(ctx, `INSERT INTO `+t+` (order_id, status, version_src, version_seq) VALUES ($1, $2, $3, $4)
            ON CONFLICT (order_id) DO NOTHING`, orderID, status, v.Src, v.Seq)
		if err != nil {
			return "", err
		}
		if tag.RowsAffected() == 1 {
			return status, nil
		}
	}
	var cur Version
	var curStatus string
	err = tx.QueryRow(ctx, `SELECT status, version_src, version_seq FROM `+t+` WHERE order_id = $1 FOR UPDATE`, orderID).
		Scan(&curStatus, &cur.Src, &cur.Seq)
	if errors.Is(err, pgx.ErrNoRows) {
		return "", nil // order.expired of an order ticketing does not know
	}
	if err != nil {
		return "", err
	}
	comparable := v.Src != "" && v.Src == cur.Src && v.Seq > 0 && cur.Seq > 0
	if comparable && v.Seq == cur.Seq && status == curStatus {
		log.Debug("ticketing: order event already applied", "orderId", orderID, "status", status, "src", v.Src, "seq", v.Seq)
		return curStatus, nil
	}
	if comparable && v.Seq <= cur.Seq || !comparable && !stateWins(curStatus, status) {
		staleTotal.Add(1)
		log.Warn("ticketing: order event not applied to order_state", "orderId", orderID, "status", status,
			"src", v.Src, "seq", v.Seq, "current", curStatus, "currentSrc", cur.Src, "currentSeq", cur.Seq,
			"reason", map[bool]string{true: "older seq", false: "step back from a final state"}[comparable])
		return curStatus, nil
	}
	if !comparable {
		log.Info("ticketing: order state across sources, applied by its meaning", "orderId", orderID, "status", status,
			"from", curStatus, "src", v.Src, "currentSrc", cur.Src)
	}
	_, err = tx.Exec(ctx, `UPDATE `+t+` SET status = $2, version_src = $3, version_seq = $4, updated_at = now() WHERE order_id = $1`,
		orderID, status, v.Src, v.Seq)
	if err != nil {
		return "", err
	}
	return status, nil
}

// AcceptInProcess is the TICKETING_MODE=inprocess path, run by payments in the transaction that makes the
// order PAID (the owner role, so the ticketing tables are written schema-qualified): snapshot is the
// order.paid snapshot (its JSON), v the version of that order.paid's outbox row (its schema and seq). The
// tickets.issue job then runs in the monolith's ticketing runner without waiting for Kafka. The ticketing
// consumer applies the same order.paid later (a no-op).
func AcceptInProcess(ctx context.Context, tx pgx.Tx, snapshot []byte, v Version, now time.Time) error {
	var snap eventsv1.OrderSnapshot
	if err := unmarshal.Unmarshal(snapshot, &snap); err != nil {
		return fmt.Errorf("tickets: in-process snapshot: %w", err)
	}
	return acceptPaid(ctx, tx, Schema, &snap, v, now, nil)
}

// Retention: ticketing keeps an order's snapshot (the buyer's e-mail: PII) this long after the order reached
// a final state or got its tickets (topic 7 d, inbox 14 d, DLQ 30 d).
const Retention = 30 * 24 * time.Hour

// CleanupOrders drops, in batches, the PII of order snapshots received and unchanged for Retention: the rows
// of orders without tickets that are final (REFUNDED, CANCELLED, EXPIRED, PARTIALLY_REFUNDED) are deleted;
// the rows of issued orders (a ticket exists, VOID ones too) lose buyerEmail / buyerName but stay, since they
// hold the show's display fields "Vé của tôi" lists (event title, show name and start, venue). A PAID order
// still waiting for its tickets keeps its snapshot. order_state rows are never deleted: they are the
// tombstones that stop a late replay (the DLQ keeps records 30 days, a replay may come later still) from
// reviving a refunded or cancelled order. For the hourly tickets.retention periodic task. n counts the rows
// deleted or scrubbed.
func CleanupOrders(ctx context.Context, pool *pgxpool.Pool) (n int64, err error) {
	for {
		tag, err := pool.Exec(ctx, `DELETE FROM order_snapshot WHERE order_id IN (
            SELECT p.order_id FROM order_snapshot p JOIN order_state s ON s.order_id = p.order_id
             WHERE p.received_at < now() - make_interval(secs => $1) AND s.updated_at < now() - make_interval(secs => $1)
               AND s.status IN ('REFUNDED', 'CANCELLED', 'EXPIRED', 'PARTIALLY_REFUNDED')
               AND NOT EXISTS (SELECT 1 FROM ticket t WHERE t.order_id = p.order_id)
             LIMIT 1000)`, Retention.Seconds())
		if err != nil {
			return n, err
		}
		n += tag.RowsAffected()
		if tag.RowsAffected() < 1000 {
			break
		}
	}
	for {
		tag, err := pool.Exec(ctx, `UPDATE order_snapshot SET payload = payload - 'buyerEmail' - 'buyerName' WHERE order_id IN (
            SELECT p.order_id FROM order_snapshot p JOIN order_state s ON s.order_id = p.order_id
             WHERE p.received_at < now() - make_interval(secs => $1) AND s.updated_at < now() - make_interval(secs => $1)
               AND (p.payload ? 'buyerEmail' OR p.payload ? 'buyerName')
               AND EXISTS (SELECT 1 FROM ticket t WHERE t.order_id = p.order_id)
             LIMIT 1000)`, Retention.Seconds())
		if err != nil {
			return n, err
		}
		n += tag.RowsAffected()
		if tag.RowsAffected() < 1000 {
			return n, nil
		}
	}
}
