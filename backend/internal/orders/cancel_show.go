package orders

// The orders.cancel_show job (07 §5.1 C1, 02 §6.5; plan services-split Task 10): closing the live orders of a
// cancelled show or event. Commerce's SaleStateService queues it (dedupe "cancel:"+showId) in the
// transaction of the cancel command, which holds sale_event → sale_show FOR UPDATE: it waited for the holds in
// flight, and every hold after it is refused (SaleSource.LockForSale). The job then closes every order of the
// show, or of the whole event when the event is cancelled, still live at run time:
//
//   - PENDING_PAYMENT → hold released (SHOW_CANCELLED) + CANCELLED (reason SALE_CANCELLED), one tx;
//   - PAID / FULFILLED / PARTIALLY_REFUNDED → refund kind SALE_CANCELLED of the paid attempt (APPROVED,
//     total − refunded) + job refund.execute; items go REFUND_PENDING. The order stays PAID until the refund
//     succeeds: the refund worker (payments) then moves it to REFUNDED and gives the sold tickets back
//     without restocking (the show is cancelled).
//
// What it closes is decided from commerce's rows (sale_event.cancelled, sale_show.status), at run time: an
// event cancel covers the orders of every show of the event (orders.event_id), so a show created while the
// event was being cancelled is not missed. Re-runnable on its own (job dedupe lasts only 7 days after done_at,
// and a repeated CancelEvent can queue it again): orders are selected by status, each is handled under
// sale_event → sale_show (FOR SHARE) → orders FOR UPDATE, the transition is conditional and refund_auto_uq
// allows one SALE_CANCELLED refund per attempt.
//
// SALE_STATE_SOURCE=catalog (the rollback): holds lock catalog's rows, and catalog records the cancel only
// after commerce's command committed. Until catalog's rows show it, a hold can still be taken, so the job
// waits (rescheduled with backoff) and closes nothing before catalog has recorded the cancel.
//
// An order that cannot be closed is logged at ERROR (alert=P1) with its consecutive-failure count; the job is
// then rescheduled with backoff and never given up (it stays blocked until every order is closed).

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
	// QueueRefund is the refund.execute job queue (handled by payments, 07 §4.4).
	QueueRefund = "refund.execute"
	// ReasonSaleCancelled is the history reason (and refund kind) of an order closed by a sale cancellation.
	ReasonSaleCancelled = "SALE_CANCELLED"

	cancelOrderBatch = 500
	// waitAlertAfter: consecutive "catalog has not recorded the cancel yet" runs before it alerts (with the
	// runner's backoff, about 17 minutes).
	waitAlertAfter = 10
)

// errNotCancelled: the catalog rows (SALE_STATE_SOURCE=catalog) do not show the cancel yet.
var errNotCancelled = errors.New("orders.cancel_show: the sale is not cancelled under the sale lock")

// HandleCancelShow is the orders.cancel_show job handler (payload {showId, eventId}). See the file comment.
func (s *Service) HandleCancelShow(ctx context.Context, payload json.RawMessage) error {
	var p struct {
		ShowID  string `json:"showId"`
		EventID string `json:"eventId"`
	}
	if err := json.Unmarshal(payload, &p); err != nil {
		// a payload no run can read: nothing to retry, but a cancel may go unclosed (selling a cancelled show)
		s.log.Error("orders.cancel_show: bad payload, nothing closed", "alert", "P1", "err", err.Error())
		return nil
	}
	if _, err := uuid.Parse(p.ShowID); err != nil {
		s.log.Error("orders.cancel_show: bad show id, nothing closed", "alert", "P1", "showId", p.ShowID, "eventId", p.EventID)
		return nil
	}
	// (a) what is cancelled, from commerce's rows (the command wrote them before it queued this job)
	var eventID string
	var eventCancelled bool
	var showStatus *string
	err := s.pool.QueryRow(ctx, `SELECT se.id::text, se.cancelled, ss.status FROM commerce.sale_show ss
      JOIN commerce.sale_event se ON se.id = ss.event_id WHERE ss.id = $1`, p.ShowID).Scan(&eventID, &eventCancelled, &showStatus)
	if errors.Is(err, pgx.ErrNoRows) {
		// no sale_show row (commerce never saw the show): the event's own cancelled flag settles an event
		// cancel; anything else waits (P1) for the row instead of finishing with the cancel unapplied
		eventID, eventCancelled, err = s.eventCancelled(ctx, p.EventID)
		if err == nil && !eventCancelled {
			err = fmt.Errorf("show %s is unknown to commerce and event %q is not cancelled", p.ShowID, p.EventID)
		}
	}
	if err != nil {
		return s.blocked(ctx, "show:"+p.ShowID, p.ShowID, err)
	}
	scopeEvent, scopeShow := "", ""
	switch {
	case eventCancelled:
		scopeEvent = eventID // every show of the event, as it is at run time
	case showStatus != nil && *showStatus == "CANCELLED":
		scopeShow = p.ShowID
	default:
		s.log.Error("orders.cancel_show: neither the show nor its event is cancelled, nothing closed", "alert", "P1",
			"showId", p.ShowID, "eventId", eventID)
		return nil
	}
	// (d) the rollback: wait until the rows holds lock (catalog's) show the cancel too
	if !s.Sale.Projection() {
		closed, err := s.saleClosed(ctx, p.ShowID)
		if err != nil {
			return s.blocked(ctx, "show:"+p.ShowID, p.ShowID, err)
		}
		if !closed {
			n := s.cancelFailed("wait:" + p.ShowID)
			if n >= waitAlertAfter {
				s.log.Error("orders.cancel_show: catalog has not recorded the cancel, waiting (repeat the admin cancel)",
					"alert", "P1", "showId", p.ShowID, "eventId", eventID, "consecutive", n)
			} else {
				s.log.Warn("orders.cancel_show: catalog has not recorded the cancel yet, waiting", "showId", p.ShowID,
					"eventId", eventID, "consecutive", n)
			}
			return jobs.ErrRetryAt{At: time.Now().Add(jobs.Backoff(int(n)))}
		}
		s.cancelFails.Delete("wait:" + p.ShowID)
	}
	if err := s.cancelOrders(ctx, p.ShowID, scopeEvent, scopeShow); err != nil {
		return s.blocked(ctx, "show:"+p.ShowID, p.ShowID, err)
	}
	s.cancelFails.Delete("show:" + p.ShowID)
	return nil
}

// eventCancelled reads commerce's cancelled flag of the event (no row, or an id that is not a uuid: false).
func (s *Service) eventCancelled(ctx context.Context, eventID string) (string, bool, error) {
	if _, err := uuid.Parse(eventID); err != nil {
		return "", false, nil
	}
	var cancelled bool
	err := s.pool.QueryRow(ctx, `SELECT cancelled FROM commerce.sale_event WHERE id = $1`, eventID).Scan(&cancelled)
	if errors.Is(err, pgx.ErrNoRows) {
		return eventID, false, nil
	}
	return eventID, cancelled, err
}

// blocked logs a failed run (alert=P1, with its consecutive count) and reschedules the job with backoff
// without counting an attempt: the job is never given up while an order is left open. A run cut short by
// its lease or by shutdown (the orders closed so far stay closed) is rescheduled the same way, logged at WARN.
func (s *Service) blocked(ctx context.Context, key, showID string, err error) error {
	if ctx.Err() != nil {
		s.log.Warn("orders.cancel_show: run interrupted, rescheduled", "showId", showID, "err", err.Error())
		return jobs.ErrRetryAt{At: time.Now().Add(time.Second)}
	}
	n := s.cancelFailed(key)
	s.log.Error("orders.cancel_show: job blocked", "alert", "P1", "showId", showID, "consecutiveFailures", n, "err", err.Error())
	return jobs.ErrRetryAt{At: time.Now().Add(jobs.Backoff(int(n)))}
}

// saleClosed reads the sale state of showID under the sale lock (s.Sale's rows).
func (s *Service) saleClosed(ctx context.Context, showID string) (bool, error) {
	var closed bool
	err := pgx.BeginFunc(ctx, s.pool, func(tx pgx.Tx) error {
		st, err := s.Sale.LockForSale(ctx, tx, showID)
		if err != nil && !errors.Is(err, catalog.ErrSalesClosed) {
			return err
		}
		closed = st.Closed()
		return nil
	})
	return closed, err
}

// cancelFailed counts one more consecutive failure of key and returns the count.
func (s *Service) cancelFailed(key string) int64 {
	v, _ := s.cancelFails.LoadOrStore(key, new(atomic.Int64))
	return v.(*atomic.Int64).Add(1)
}

// cancelOrders closes every live order of the event (eventID != "") or of the show. Orders already handled
// (CANCELLED, or paid with a SALE_CANCELLED refund) are not selected again. All orders are tried; a failing
// one is logged at ERROR (alert=P1) with its consecutive-failure count and the errors are returned after.
func (s *Service) cancelOrders(ctx context.Context, jobShow, eventID, showID string) error {
	var errs []error
	col, id := "show_id", showID // index orders_show_status / orders_event_status
	if eventID != "" {
		col, id = "event_id", eventID
	}
	after := uuid.Nil.String()
	for ctx.Err() == nil {
		rows, err := s.pool.Query(ctx, `SELECT o.id::text, o.show_id::text FROM orders o
          WHERE o.`+col+` = $1::uuid AND o.id > $2::uuid
            AND (o.status = 'PENDING_PAYMENT'
                 OR (o.status IN ('PAID','FULFILLED','PARTIALLY_REFUNDED')
                     AND NOT EXISTS (SELECT 1 FROM refund r WHERE r.payment_attempt_id = o.paid_attempt_id
                                       AND r.kind = 'SALE_CANCELLED' AND r.status <> 'REJECTED')))
          ORDER BY o.id LIMIT $3`, id, after, cancelOrderBatch)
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
			if err := s.cancelForSale(ctx, o.order, o.show, eventID); err != nil {
				n := s.cancelFailed("order:" + o.order)
				s.log.Error("orders.cancel_show: order not closed", "alert", "P1", "jobShowId", jobShow, "orderId", o.order,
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

// cancelForSale closes one order of a cancelled show, in one tx under sale_event → sale_show (FOR SHARE) →
// orders FOR UPDATE → (inventory) → refund. A sale that is not cancelled under the lock is never closed on:
// the order is left alone and reported (errNotCancelled). eventScope (an event cancel) decides for an order
// whose show commerce has no sale_show row (the projection locker finds no row): the event's cancelled flag,
// read under sale_event FOR SHARE.
func (s *Service) cancelForSale(ctx context.Context, orderID, showID, eventScope string) error {
	_, err := pgerr.TxRetry(ctx, s.pool, true, func(tx pgx.Tx) (struct{}, error) {
		sale, err := s.Sale.LockForSale(ctx, tx, showID)
		if err != nil && !errors.Is(err, catalog.ErrSalesClosed) {
			return struct{}{}, err
		}
		if !sale.Closed() && sale.EventID == "" && eventScope != "" && s.Sale.Projection() {
			var cancelled bool
			err := tx.QueryRow(ctx, `SELECT cancelled FROM commerce.sale_event WHERE id = $1 FOR SHARE`, eventScope).Scan(&cancelled)
			if err != nil && !errors.Is(err, pgx.ErrNoRows) {
				return struct{}{}, err
			}
			if cancelled {
				sale.EventStatus = "CANCELLED"
			}
		}
		if !sale.Closed() {
			return struct{}{}, fmt.Errorf("%w (show %s: event %q, show %q)", errNotCancelled, showID, sale.EventStatus, sale.ShowStatus)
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
		s.log.Error("orders.cancel_show: paid order without a paid attempt", "orderId", o.ID, "status", o.Status)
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
	s.log.Warn("orders.cancel_show: sale cancelled, refunding a paid order", "refundId", got, "orderId", o.ID, "amount", amount)
	if err := jobs.Enqueue(ctx, tx, QueueRefund, "refund:"+got, map[string]string{"refundId": got}, time.Now()); err != nil {
		return err
	}
	return outbox.Add(ctx, tx, "payment", o.ID, "refund.approved", map[string]any{
		"refundId": got, "orderId": o.ID, "orderItemIds": items, "kind": ReasonSaleCancelled,
		"voidReason": "SHOW_CANCELLED", "amount": Money(amount)})
}

// errRollback undoes a tx that turned out to have nothing to do.
var errRollback = errors.New("orders: nothing to do")
