package orders

// Consumer of the admin's sale cancellations (07 §5.1 C1, 02 §6.5): catalog.show.cancelled and
// catalog.event.cancelled from the outbox (written by internal/catalogadmin in the cancel tx, which holds
// event → show FOR UPDATE). Every order of the cancelled show(s) still live at run time is closed:
//
//   - PENDING_PAYMENT → hold released (SHOW_CANCELLED) + CANCELLED (reason SALE_CANCELLED), one tx;
//   - PAID / FULFILLED / PARTIALLY_REFUNDED → refund kind SALE_CANCELLED of the paid attempt (APPROVED,
//     total − refunded) + job refund.execute; items go REFUND_PENDING. The order stays PAID until the refund
//     succeeds: the refund worker (payments) then moves it to REFUNDED and gives the sold tickets back
//     without restocking (the show is cancelled).
//
// Re-runnable: orders are selected by status at run time (no order can be created after the cancel commit,
// LockForSale), each order is handled under event → show (FOR SHARE) → orders FOR UPDATE, the transition is
// conditional and refund_auto_uq allows one SALE_CANCELLED refund per attempt. The cursor
// (waiting_room_outbox_cursor, consumer "orders.cancel") follows the pattern of wr/adapters/order_events.go:
// keyset on (created_at, id) plus a re-read of the 30 s behind it for events whose tx committed late.

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"sync/atomic"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"

	"github.com/dticket/backend/internal/catalog"
	"github.com/dticket/backend/internal/inventory"
	"github.com/dticket/backend/internal/jobs"
	"github.com/dticket/backend/internal/outbox"
	"github.com/dticket/backend/internal/pgerr"
)

const (
	// CancelConsumerName is the waiting_room_outbox_cursor.consumer row of this consumer.
	CancelConsumerName = "orders.cancel"
	// QueueRefund is the refund.execute job queue (handled by payments, 07 §4.4).
	QueueRefund = "refund.execute"
	// EventShowCancelled / EventEventCancelled are the outbox types written by catalogadmin.
	EventShowCancelled  = "catalog.show.cancelled"
	EventEventCancelled = "catalog.event.cancelled"
	// ReasonSaleCancelled is the history reason (and refund kind) of an order closed by a sale cancellation.
	ReasonSaleCancelled = "SALE_CANCELLED"
	// CancelConsumerPeriod is how often the consumer polls the outbox.
	CancelConsumerPeriod = 5 * time.Second

	cancelOverlap    = 30 * time.Second
	cancelSettle     = 300 * time.Millisecond
	cancelEventBatch = 100
	cancelOrderBatch = 500
)

type cancelEvent struct {
	ID, CreatedAt, Type string
	Payload             []byte
	Overlap             bool
}

// ConsumeCancellations processes every cancellation event after the consumer's cursor (and re-reads the
// overlap window) and returns how many new events it consumed. The cursor advances only past a batch whose
// orders were all handled: an error leaves it for the next run.
func (s *Service) ConsumeCancellations(ctx context.Context) (int, error) {
	total := 0
	for ctx.Err() == nil {
		var lastID, lastAt *string
		err := s.pool.QueryRow(ctx, `SELECT last_id::text, last_created_at::text FROM waiting_room_outbox_cursor
          WHERE consumer = $1`, CancelConsumerName).Scan(&lastID, &lastAt)
		if err != nil && !errors.Is(err, pgx.ErrNoRows) {
			return total, err
		}
		evs, err := s.pollCancellations(ctx, lastAt, lastID)
		if err != nil {
			return total, err
		}
		var newest *cancelEvent
		n := 0
		for i := range evs {
			ev := &evs[i]
			if err := s.handleCancellation(ctx, *ev); err != nil {
				// still blocks the cursor (never skipped): retried on the next run, loudly
				n := s.cancelFailed("event:" + ev.ID)
				s.log.Error("orders.cancel: event failed, consumer blocked", "alert", "P1", "eventId", ev.ID,
					"type", ev.Type, "consecutiveFailures", n, "err", err.Error())
				return total, fmt.Errorf("orders.cancel: event %s: %w", ev.ID, err)
			}
			s.cancelFails.Delete("event:" + ev.ID)
			if !ev.Overlap {
				newest, n = ev, n+1
			}
		}
		if newest == nil {
			return total, nil
		}
		if _, err := s.pool.Exec(ctx, `INSERT INTO waiting_room_outbox_cursor (consumer, last_id, last_created_at)
          VALUES ($1, $2, $3::timestamptz)
          ON CONFLICT (consumer) DO UPDATE SET last_id = EXCLUDED.last_id, last_created_at = EXCLUDED.last_created_at`,
			CancelConsumerName, newest.ID, newest.CreatedAt); err != nil {
			return total, err
		}
		total += n
		if n < cancelEventBatch {
			return total, nil
		}
	}
	return total, ctx.Err()
}

// pollCancellations reads the next batch after the cursor (rows younger than cancelSettle wait) and the
// overlap window behind it, in (created_at, id) order.
func (s *Service) pollCancellations(ctx context.Context, lastAt, lastID *string) ([]cancelEvent, error) {
	rows, err := s.pool.Query(ctx, `WITH batch AS (
         SELECT id, created_at, type, payload, false AS overlap FROM outbox
          WHERE type = ANY($1::text[])
            AND ($2::timestamptz IS NULL OR (created_at, id) > ($2::timestamptz, $3::uuid))
            AND created_at < now() - make_interval(secs => $5::double precision)
          ORDER BY created_at, id LIMIT $4
       ), overlap AS (
         SELECT id, created_at, type, payload, true AS overlap FROM outbox
          WHERE type = ANY($1::text[]) AND $2::timestamptz IS NOT NULL
            AND created_at >= $2::timestamptz - make_interval(secs => $6::double precision)
            AND (created_at, id) <= ($2::timestamptz, $3::uuid)
       )
       SELECT id::text, created_at::text, type, payload::text, overlap FROM (
         SELECT * FROM overlap UNION ALL SELECT * FROM batch) e
       ORDER BY created_at, id`,
		[]string{EventShowCancelled, EventEventCancelled}, lastAt, lastID, cancelEventBatch,
		cancelSettle.Seconds(), cancelOverlap.Seconds())
	if err != nil {
		return nil, err
	}
	return pgx.CollectRows(rows, func(r pgx.CollectableRow) (cancelEvent, error) {
		var ev cancelEvent
		var p string
		err := r.Scan(&ev.ID, &ev.CreatedAt, &ev.Type, &p, &ev.Overlap)
		ev.Payload = []byte(p)
		return ev, err
	})
}

// handleCancellation closes the live orders of the show (catalog.show.cancelled) or of every show of the
// event (catalog.event.cancelled). A payload without a valid id is logged and skipped.
func (s *Service) handleCancellation(ctx context.Context, ev cancelEvent) error {
	var p struct {
		ShowID  string `json:"showId"`
		EventID string `json:"eventId"`
	}
	if err := json.Unmarshal(ev.Payload, &p); err != nil {
		s.log.Error("orders.cancel: bad payload", "eventId", ev.ID, "type", ev.Type, "err", err.Error())
		return nil
	}
	var shows []string
	switch ev.Type {
	case EventShowCancelled:
		if _, err := uuid.Parse(p.ShowID); err != nil {
			s.log.Error("orders.cancel: bad show id", "eventId", ev.ID, "showId", p.ShowID)
			return nil
		}
		shows = []string{p.ShowID}
	case EventEventCancelled:
		if _, err := uuid.Parse(p.EventID); err != nil {
			s.log.Error("orders.cancel: bad event id", "eventId", ev.ID, "catalogEventId", p.EventID)
			return nil
		}
		rows, err := s.pool.Query(ctx, `SELECT id::text FROM show WHERE event_id = $1 ORDER BY id`, p.EventID)
		if err != nil {
			return err
		}
		if shows, err = pgx.CollectRows(rows, pgx.RowTo[string]); err != nil {
			return err
		}
	default:
		return nil
	}
	if len(shows) == 0 {
		return nil
	}
	return s.cancelOrders(ctx, ev.ID, shows)
}

// cancelFailed counts one more consecutive failure of key and returns the count.
func (s *Service) cancelFailed(key string) int64 {
	v, _ := s.cancelFails.LoadOrStore(key, new(atomic.Int64))
	return v.(*atomic.Int64).Add(1)
}

// CancelOrdersOfShows closes every live order of shows (see the file comment). Orders already handled
// (CANCELLED, or paid with a SALE_CANCELLED refund) are not selected again. All orders are tried; the
// first error is returned after.
func (s *Service) CancelOrdersOfShows(ctx context.Context, shows []string) error {
	return s.cancelOrders(ctx, "", shows)
}

// cancelOrders is CancelOrdersOfShows for outbox event eventID ("" = a direct call): a failing order is
// logged at ERROR (alert=P1) with its consecutive-failure count.
func (s *Service) cancelOrders(ctx context.Context, eventID string, shows []string) error {
	var errs []error
	after := uuid.Nil.String()
	for ctx.Err() == nil {
		rows, err := s.pool.Query(ctx, `SELECT o.id::text, o.show_id::text FROM orders o
          WHERE o.show_id = ANY($1::uuid[]) AND o.id > $2::uuid
            AND (o.status = 'PENDING_PAYMENT'
                 OR (o.status IN ('PAID','FULFILLED','PARTIALLY_REFUNDED')
                     AND NOT EXISTS (SELECT 1 FROM refund r WHERE r.payment_attempt_id = o.paid_attempt_id
                                       AND r.kind = 'SALE_CANCELLED' AND r.status <> 'REJECTED')))
          ORDER BY o.id LIMIT $3`, shows, after, cancelOrderBatch)
		if err != nil {
			return err
		}
		type ref struct{ order, show string }
		list, err := pgx.CollectRows(rows, func(r pgx.CollectableRow) (ref, error) {
			var v ref
			return v, r.Scan(&v.order, &v.show)
		})
		if err != nil {
			return err
		}
		for _, o := range list {
			if err := s.cancelForSale(ctx, o.order, o.show); err != nil {
				n := s.cancelFailed("order:" + o.order)
				s.log.Error("orders.cancel: order not closed", "alert", "P1", "eventId", eventID, "orderId", o.order,
					"consecutiveFailures", n, "err", err.Error())
				errs = append(errs, fmt.Errorf("order %s: %w", o.order, err))
			} else {
				s.cancelFails.Delete("order:" + o.order)
			}
			after = o.order
		}
		if len(list) < cancelOrderBatch {
			break
		}
	}
	if err := errors.Join(errs...); err != nil {
		return err
	}
	return ctx.Err()
}

// cancelForSale closes one order of a cancelled show, in one tx under event → show (FOR SHARE) → orders
// FOR UPDATE → (inventory) → refund.
func (s *Service) cancelForSale(ctx context.Context, orderID, showID string) error {
	_, err := pgerr.TxRetry(ctx, s.pool, true, func(tx pgx.Tx) (struct{}, error) {
		sale, err := catalog.LockForSale(ctx, tx, showID)
		if err != nil && !errors.Is(err, catalog.ErrSalesClosed) {
			return struct{}{}, err
		}
		if !sale.Closed() { // a cancellation is final: never seen, but never close a live sale on it
			s.log.Error("orders.cancel: show is not cancelled, order left alone", "orderId", orderID, "showId", showID,
				"eventStatus", sale.EventStatus, "showStatus", sale.ShowStatus)
			return struct{}{}, nil
		}
		o, err := LockOrder(ctx, tx, orderID)
		if err != nil {
			return struct{}{}, err
		}
		switch o.Status {
		case StatusPendingPayment:
			return struct{}{}, s.cancelPending(ctx, tx, o)
		case StatusPaid, StatusFulfilled, StatusPartiallyRefunded:
			return struct{}{}, s.refundPaid(ctx, tx, o)
		}
		return struct{}{}, nil
	})
	if errors.Is(err, errRollback) {
		return nil
	}
	return err
}

func (s *Service) cancelPending(ctx context.Context, tx pgx.Tx, o Order) error {
	if o.HoldID != nil {
		if _, err := inventory.ReleaseHold(ctx, tx, *o.HoldID, "SHOW_CANCELLED"); err != nil {
			return err
		}
	}
	ok, err := Transition(ctx, tx, o.ID, []Status{StatusPendingPayment}, StatusCancelled, ReasonSaleCancelled)
	if err != nil || !ok {
		return err
	}
	return outbox.Add(ctx, tx, "order", o.ID, "order.cancelled", map[string]any{
		"orderId": o.ID, "customerId": o.CustomerID, "showId": o.ShowID, "reason": ReasonSaleCancelled})
}

// refundPaid approves a SALE_CANCELLED refund of what is left of the order on its paid attempt (02 §6.2:
// items → REFUND_PENDING, refund.approved with voidReason SHOW_CANCELLED) and schedules refund.execute.
// What is left = total − refunded_amount − the live staff / customer refunds of the paid attempt not yet
// finished (REQUESTED / APPROVED / PROCESSING / FAILED — FAILED is retried by the refund worker and can
// still reach SUCCEEDED): those will add to refunded_amount when they succeed, so refunding them again here
// would return more than was paid (e.g. a PARTIALLY_REFUNDED order with a customer refund in flight).
// MANUAL_REQUIRED is not subtracted: it is terminal for the worker until staff act, and staff must
// reconcile it by hand against this SALE_CANCELLED refund. System refunds never count: they do not move
// refunded_amount.
func (s *Service) refundPaid(ctx context.Context, tx pgx.Tx, o Order) error {
	if o.PaidAttemptID == nil {
		s.log.Error("orders.cancel: paid order without a paid attempt", "orderId", o.ID, "status", o.Status)
		return nil
	}
	var pending int64
	if err := tx.QueryRow(ctx, `SELECT coalesce(sum(amount), 0) FROM refund WHERE payment_attempt_id = $1
      AND source <> 'SYSTEM' AND status IN ('REQUESTED','APPROVED','PROCESSING','FAILED')`, *o.PaidAttemptID).Scan(&pending); err != nil {
		return err
	}
	amount := o.Total - o.Refunded - pending
	if amount <= 0 {
		return nil
	}
	rows, err := tx.Query(ctx, `UPDATE order_item SET status = 'REFUND_PENDING', updated_at = now()
      WHERE order_id = $1 AND status = 'ACTIVE' RETURNING id::text`, o.ID)
	if err != nil {
		return err
	}
	items, err := pgx.CollectRows(rows, pgx.RowTo[string])
	if err != nil {
		return err
	}
	id, err := uuid.NewV7()
	if err != nil {
		return err
	}
	// provider_refund_ref stays NULL: the refund worker derives it from the id on its first call
	var got string
	err = tx.QueryRow(ctx, `INSERT INTO refund (id, order_id, payment_attempt_id, kind, status, method, amount, reason,
        source, approved_at)
      VALUES ($1, $2, $3, 'SALE_CANCELLED', 'APPROVED', 'PROVIDER_API', $4, 'the show or event was cancelled', 'SYSTEM', now())
      ON CONFLICT (payment_attempt_id, kind)
        WHERE kind IN ('LATE_PAYMENT','DUPLICATE_PAYMENT','SALE_CANCELLED','AMOUNT_MISMATCH') AND status <> 'REJECTED'
      DO NOTHING RETURNING id::text`, id, o.ID, *o.PaidAttemptID, amount).Scan(&got)
	if errors.Is(err, pgx.ErrNoRows) {
		return errRollback // already refunded: undo the item update
	}
	if err != nil {
		return err
	}
	if items == nil {
		items = []string{}
	}
	s.log.Warn("orders.cancel: sale cancelled, refunding a paid order", "refundId", got, "orderId", o.ID, "amount", amount)
	if err := jobs.Enqueue(ctx, tx, QueueRefund, "refund:"+got, map[string]string{"refundId": got}, time.Now()); err != nil {
		return err
	}
	return outbox.Add(ctx, tx, "payment", o.ID, "refund.approved", map[string]any{
		"refundId": got, "orderId": o.ID, "orderItemIds": items, "kind": ReasonSaleCancelled,
		"voidReason": "SHOW_CANCELLED", "amount": Money(amount)})
}

// errRollback undoes a tx that turned out to have nothing to do.
var errRollback = errors.New("orders: nothing to do")
