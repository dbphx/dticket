package payments

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"

	"github.com/dticket/backend/internal/catalog"
	"github.com/dticket/backend/internal/inventory"
	"github.com/dticket/backend/internal/jobs"
	"github.com/dticket/backend/internal/orders"
	"github.com/dticket/backend/internal/outbox"
	"github.com/dticket/backend/internal/pgerr"
)

const (
	// maxRefundCalls: gateway refund calls before a refund goes MANUAL_REQUIRED (02 §6.2: retry ≤ 5).
	maxRefundCalls = 5
	// refundRecheck: a refund the gateway reports as processing is queried again after this (02 §6.3: +10m).
	refundRecheck = 10 * time.Minute
	// refundStalledAfter: gateway failures in a row before REFUND_STALLED opens. With refundBackoff the 7th
	// failure comes 1+2+4+8+16+32 = 63 minutes after the first: about one hour, as intended.
	refundStalledAfter = 7
	// refundBackoffMax caps the wait between two tries of a refund whose gateway keeps failing.
	refundBackoffMax = time.Hour
)

// refundBackoff is the wait after the n-th gateway failure in a row: 1, 2, 4, 8, 16, 32 minutes, then every
// hour, for as long as it takes (REFUND_STALLED tells staff after refundStalledAfter).
func refundBackoff(n int) time.Duration {
	if n < 1 {
		n = 1
	}
	if n > 7 {
		return refundBackoffMax
	}
	return min(time.Duration(1<<(n-1))*time.Minute, refundBackoffMax)
}

type refundRow struct {
	ID, OrderID, AttemptID, Kind, Status, Ref string
	Amount, AttemptAmount                     int64
	Calls                                     int
	HandedBack                                bool
}

// HandleRefund is the refund.execute job (02 §6.2–§6.3) for the system refunds Apply creates (LATE_PAYMENT,
// DUPLICATE_PAYMENT, SALE_CANCELLED, and AMOUNT_MISMATCH once staff approve it). requestId = the refund's own
// ref, generated once. Before calling the gateway again after an earlier call (an error, a crash, a lost
// answer), the refund is queried at the gateway first, so money is never returned twice. Each call is
// claimed in its own committed UPDATE (attempt_count fencing) before the gateway is called.
//
// A gateway that fails (unreachable, an error answer, a failed query before calling again, a non-final
// refusal) does not fail the job (GO-API-127, sandbox report B4): the refund stays retryable, its failures in a
// row are counted (refund.gateway_errors) and the job is rescheduled after refundBackoff. After
// refundStalledAfter failures in a row a REFUND_STALLED incident makes it visible (once per refund) while the
// retries go on. The refund is never called again without a query answer first (02 §6.3).
//
// A database error fails the job (the runner retries it); when the job's last attempt (job.max_attempts)
// still fails, REFUND_STALLED opens too.
func (s *Service) HandleRefund(ctx context.Context, payload json.RawMessage) error {
	err := s.handleRefund(ctx, payload)
	var retry jobs.ErrRetryAt
	if err == nil || errors.As(err, &retry) {
		return err
	}
	var j refundJob
	if json.Unmarshal(payload, &j) == nil && j.RefundID != "" {
		s.refundStalled(ctx, j.RefundID, err, true)
	}
	return err
}

// refundStalled opens the refund's REFUND_STALLED incident (once per refund): after refundStalledAfter
// gateway failures in a row, or (jobDone) when its job has used its last attempt.
func (s *Service) refundStalled(ctx context.Context, refundID string, cause error, jobDone bool) {
	if _, err := uuid.Parse(refundID); err != nil {
		return
	}
	tag, err := s.pool.Exec(ctx, `INSERT INTO payment_incident (order_id, attempt_id, type, details)
      SELECT r.order_id, r.payment_attempt_id, 'REFUND_STALLED',
             jsonb_build_object('refundId', r.id::text, 'error', left($2, 500), 'gatewayErrors', r.gateway_errors,
               'refundCalls', r.attempt_count, 'jobOutOfAttempts', $3::boolean)
        FROM refund r
       WHERE r.id = $1 AND r.status IN ('APPROVED','FAILED','PROCESSING')
         AND (NOT $3 OR EXISTS (SELECT 1 FROM job j WHERE j.dedupe_key = 'refund:' || r.id::text AND j.attempts >= j.max_attempts))
         AND NOT EXISTS (SELECT 1 FROM payment_incident i WHERE i.type = 'REFUND_STALLED' AND i.details->>'refundId' = r.id::text)
      ON CONFLICT ((details->>'refundId')) WHERE type = 'REFUND_STALLED' AND status = 'OPEN' DO NOTHING`,
		refundID, cause.Error(), jobDone)
	if err != nil {
		s.log.Error("refund.execute: stalled check failed", "refundId", refundID, "err", err.Error())
		return
	}
	if tag.RowsAffected() > 0 {
		s.log.Error("refund.execute: refund stalled, staff must look (retries go on)", "alert", "P2", "refundId", refundID,
			"jobOutOfAttempts", jobDone, "err", cause.Error())
	}
}

// refundRetry records a gateway failure of refund r (one more in a row, the reason) and reschedules its job
// after refundBackoff; REFUND_STALLED opens at refundStalledAfter. The refund's status is left as it is
// (FAILED after a failed call: retryable).
// apiDown: the call itself failed (counts towards GATEWAY_API_DOWN); false for a refusal the gateway answered.
func (s *Service) refundRetry(ctx context.Context, r refundRow, provider Method, op string, cause error, apiDown bool) error {
	if apiDown {
		s.gatewayFailed(ctx, provider, op, cause)
	} else {
		GatewayErrors.Add(string(provider)+"."+op, 1)
	}
	var n int
	// updated_at stays: a failed retry is not progress, so R1 (refund unchanged > 24 h) still reports it
	if err := s.pool.QueryRow(ctx, `UPDATE refund SET gateway_errors = gateway_errors + 1, failure_reason = left($2, 500)
      WHERE id = $1 RETURNING gateway_errors`, r.ID, cause.Error()).Scan(&n); err != nil {
		return err
	}
	wait := refundBackoff(n)
	s.log.Warn("refund.execute: gateway failed, refund retried later", "refundId", r.ID, "provider", provider, "op", op,
		"failuresInARow", n, "retryIn", wait.String(), "err", cause.Error())
	if n >= refundStalledAfter {
		s.refundStalled(ctx, r.ID, cause, false)
	}
	return jobs.ErrRetryAt{At: time.Now().Add(wait)}
}

// refundAnswered resets the refund's failures in a row: the gateway answered.
func (s *Service) refundAnswered(ctx context.Context, r refundRow, provider Method) error {
	s.gatewayOK(ctx, provider)
	_, err := s.pool.Exec(ctx, `UPDATE refund SET gateway_errors = 0 WHERE id = $1 AND gateway_errors <> 0`, r.ID)
	return err
}

func (s *Service) handleRefund(ctx context.Context, payload json.RawMessage) error {
	var j refundJob
	if err := json.Unmarshal(payload, &j); err != nil {
		return fmt.Errorf("refund.execute: bad payload: %w", err)
	}
	if _, err := uuid.Parse(j.RefundID); err != nil {
		return fmt.Errorf("refund.execute: bad refund id %q", j.RefundID)
	}
	var r refundRow
	err := s.pool.QueryRow(ctx, `SELECT r.id::text, r.order_id::text, r.payment_attempt_id::text, r.kind::text, r.status::text,
        coalesce(r.provider_refund_ref, ''), r.amount, a.amount, r.attempt_count,
        r.handback_since IS NOT NULL
      FROM refund r JOIN payment_attempt a ON a.id = r.payment_attempt_id WHERE r.id = $1`, j.RefundID).
		Scan(&r.ID, &r.OrderID, &r.AttemptID, &r.Kind, &r.Status, &r.Ref, &r.Amount, &r.AttemptAmount, &r.Calls, &r.HandedBack)
	if errors.Is(err, pgx.ErrNoRows) {
		return nil
	}
	if err != nil {
		return err
	}
	switch r.Status {
	case "APPROVED", "FAILED", "PROCESSING":
	default: // REQUESTED waits for approval; SUCCEEDED / MANUAL_REQUIRED / REJECTED are final for the worker
		return nil
	}
	switch r.Kind {
	case kindLatePayment, kindDuplicatePayment, kindSaleCancelled, kindAmountMismatch:
	default: // CUSTOMER / EVENT_CANCELLED also move the order's refunded_amount: not built yet
		s.log.Error("refund.execute: unsupported refund kind", "refundId", r.ID, "kind", r.Kind)
		return nil
	}
	a, err := loadAttempt(ctx, s.pool, r.AttemptID)
	if err != nil {
		return err
	}
	p, ok := s.providers[a.Provider]
	if !ok {
		if !knownProvider(a.Provider) { // no build has an adapter for it: staff refund it by hand
			return s.refundManual(ctx, r, "no adapter for gateway "+string(a.Provider), "")
		}
		// this process runs without that gateway (PAYMENT_METHODS): leave the job to a worker that has it
		age, err := s.handBack(ctx, "refund", r.ID, a.Provider, "refund")
		if err != nil {
			return err
		}
		if age >= handbackAlertAfter { // nobody has done it for 30 minutes: staff must know
			s.refundStalled(ctx, r.ID, fmt.Errorf("no worker has provider %s (handed back for %s)", a.Provider,
				age.Round(time.Minute)), false) // once per refund
			s.openGatewayIncident(ctx, "GATEWAY_NO_WORKER", a.Provider, map[string]any{"refundId": r.ID,
				"handedBackForSeconds": int(age.Seconds())}) // once per gateway: the page
		}
		return jobs.ErrRetryAt{At: time.Now().Add(missingGatewayRetry)}
	}
	if r.HandedBack { // this worker has the gateway: the hand-back is over
		if _, err := s.pool.Exec(ctx, `UPDATE refund SET handback_since = NULL WHERE id = $1`, r.ID); err != nil {
			return err
		}
		s.closeNoWorkerIfClear(ctx, a.Provider)
	}
	if r.Ref == "" {
		r.Ref = refundRef(uuid.MustParse(r.ID))
	}
	// full = the whole transaction amount: the attempt's amount, or for AMOUNT_MISMATCH what was actually
	// received (the refund's amount, set from the gateway's result)
	full := r.Amount >= r.AttemptAmount || r.Kind == kindAmountMismatch
	req := RefundReq{RefundID: r.ID, RefundRef: r.Ref, Attempt: a, Amount: r.Amount, Full: full, Reason: r.Kind, CreatedBy: "system"}

	if r.Calls > 0 { // called before: ask the gateway what became of it first (02 §6.3)
		qctx, cancel := context.WithTimeout(ctx, gatewayTimeout)
		qr, err := auditedRefund(qctx, "refund_query", p.QueryRefund, req)
		cancel()
		if err != nil { // no proof the earlier call did not happen: never call again now
			return s.refundRetry(ctx, r, a.Provider, "query_refund", fmt.Errorf("refund %s: query: %w", r.ID, err), true)
		}
		if err := s.refundAnswered(ctx, r, a.Provider); err != nil {
			return err
		}
		switch {
		case qr.Status == RefundSucceeded:
			return s.refundSucceeded(ctx, r, qr)
		case qr.Status == RefundProcessing:
			return s.refundProcessing(ctx, r)
		case qr.Status == RefundFailed && qr.Permanent:
			return s.refundManual(ctx, r, "gateway refused: "+qr.ResultCode+" "+qr.Message, qr.ResultCode)
		}
		// NOT_FOUND, or a failure that may pass: call again
	}
	if r.Calls >= maxRefundCalls {
		return s.refundManual(ctx, r, fmt.Sprintf("%d gateway calls failed", r.Calls), "")
	}
	tag, err := s.pool.Exec(ctx, `UPDATE refund SET status = 'PROCESSING', attempt_count = attempt_count + 1,
        provider_refund_ref = $3, updated_at = now()
      WHERE id = $1 AND attempt_count = $2 AND status IN ('APPROVED','FAILED','PROCESSING')`, r.ID, r.Calls, r.Ref)
	if err != nil {
		return err
	}
	if tag.RowsAffected() != 1 { // another run claimed this call: look again later
		return jobs.ErrRetryAt{At: time.Now().Add(time.Minute)}
	}
	r.Calls++
	cctx, cancel := context.WithTimeout(ctx, gatewayTimeout)
	res, cerr := auditedRefund(cctx, "refund", p.Refund, req)
	cancel()
	if cerr != nil { // the call may or may not have reached the gateway: the next run queries first
		if _, err := s.pool.Exec(ctx, `UPDATE refund SET status = 'FAILED', failure_reason = left($2, 500), updated_at = now()
          WHERE id = $1 AND status = 'PROCESSING'`, r.ID, cerr.Error()); err != nil {
			return err
		}
		return s.refundRetry(ctx, r, a.Provider, "refund", fmt.Errorf("refund %s: %w", r.ID, cerr), true)
	}
	if err := s.refundAnswered(ctx, r, a.Provider); err != nil {
		return err
	}
	switch {
	case res.Status == RefundSucceeded:
		return s.refundSucceeded(ctx, r, res)
	case res.Status == RefundProcessing:
		return s.refundProcessing(ctx, r)
	case res.Permanent:
		return s.refundManual(ctx, r, "gateway refused: "+res.ResultCode+" "+res.Message, res.ResultCode)
	}
	if _, err := s.pool.Exec(ctx, `UPDATE refund SET status = 'FAILED', failure_reason = left($2, 500), updated_at = now()
      WHERE id = $1 AND status = 'PROCESSING'`, r.ID, res.ResultCode+" "+res.Message); err != nil {
		return err
	}
	// a refusal that may pass on retry (maxRefundCalls bounds these calls)
	return s.refundRetry(ctx, r, a.Provider, "refund", fmt.Errorf("refund %s: gateway answered %s %s", r.ID, res.ResultCode, res.Message), false)
}

// refundSucceeded closes the refund and announces it (refund.completed). System refunds do not change the
// order (its refunded_amount counts only refunds of the paid ticket, 02 §4.4, §6.2) — except SALE_CANCELLED
// of the order's paid attempt (the orders cancel consumer's refund of a PAID order of a cancelled show):
// in the same tx, under event → show (FOR SHARE) → orders FOR UPDATE, the sold tickets are given back
// without restocking (inventory.ReleaseSold, restock=false: the show is cancelled), the items go REFUNDED,
// refunded_amount grows and the order goes REFUNDED / PARTIALLY_REFUNDED (02 §3.2) with order.refunded.
// The refund row is updated last (lock order … → inventory → refund); 0 rows (already SUCCEEDED) rolls
// the whole tx back, so a second delivery never releases twice.
func (s *Service) refundSucceeded(ctx context.Context, r refundRow, res RefundResult) error {
	var showID string
	if r.Kind == kindSaleCancelled {
		if err := s.pool.QueryRow(ctx, `SELECT show_id::text FROM orders WHERE id = $1`, r.OrderID).Scan(&showID); err != nil {
			return err
		}
	}
	_, err := pgerr.TxRetry(ctx, s.pool, false, func(tx pgx.Tx) (struct{}, error) {
		var to orders.Status
		if showID != "" {
			if _, err := s.Sale.LockForSale(ctx, tx, showID); err != nil && !errors.Is(err, catalog.ErrSalesClosed) {
				return struct{}{}, err
			}
		}
		// every refund: refund.completed is keyed by the order, so its events of one order are written under
		// the order lock (orders → refund) and their seq order is their commit order (outbox relay)
		o, err := orders.LockOrder(ctx, tx, r.OrderID)
		if err != nil {
			return struct{}{}, err
		}
		if showID != "" {
			if to, err = s.refundOrder(ctx, tx, o, r); err != nil {
				return struct{}{}, err
			}
		}
		tag, err := tx.Exec(ctx, `UPDATE refund SET status = 'SUCCEEDED', completed_at = now(), failure_reason = NULL, handback_since = NULL,
            provider_refund_txn_id = coalesce($2, provider_refund_txn_id), updated_at = now()
          WHERE id = $1 AND status <> 'SUCCEEDED'`, r.ID, nonEmpty(res.ProviderRefundTxnID))
		if err != nil {
			return struct{}{}, err
		}
		if tag.RowsAffected() == 0 {
			return struct{}{}, errRefundDone
		}
		s.log.Info("refund succeeded", "refundId", r.ID, "orderId", r.OrderID, "amount", r.Amount, "orderStatus", to)
		return struct{}{}, outbox.Add(ctx, tx, "payment", r.OrderID, "refund.completed", map[string]any{"refundId": r.ID, "orderId": r.OrderID,
			"orderItemIds": []string{}, "kind": r.Kind, "amount": orders.Money(r.Amount), "completedAt": time.Now().UTC()})
	})
	if errors.Is(err, errRefundDone) {
		return nil
	}
	return err
}

// errRefundDone: the refund was already SUCCEEDED (a second delivery); the tx is rolled back.
var errRefundDone = errors.New("payments: refund already succeeded")

// refundOrder applies a succeeded SALE_CANCELLED refund to its order when the refund is of the order's paid
// attempt and the order is still PAID / FULFILLED / PARTIALLY_REFUNDED; "" when the order is not changed
// (e.g. a PENDING_PAYMENT order paid after the cancel: Apply already made it CANCELLED).
func (s *Service) refundOrder(ctx context.Context, tx pgx.Tx, o orders.Order, r refundRow) (orders.Status, error) {
	if o.PaidAttemptID == nil || *o.PaidAttemptID != r.AttemptID {
		return "", nil
	}
	switch o.Status {
	case orders.StatusPaid, orders.StatusFulfilled, orders.StatusPartiallyRefunded:
	default:
		return "", nil
	}
	var done bool
	if err := tx.QueryRow(ctx, `SELECT status = 'SUCCEEDED' FROM refund WHERE id = $1`, r.ID).Scan(&done); err != nil {
		return "", err
	}
	if done { // only this path (under the order lock) completes such a refund
		return "", errRefundDone
	}
	if err := inventory.ReleaseSold(ctx, tx, o.ID, false); err != nil {
		return "", err
	}
	// the items this refund makes REFUNDED: ticketing voids their tickets (order.refunded orderItemIds)
	rows, err := tx.Query(ctx, `UPDATE order_item SET status = 'REFUNDED',
        refunded_amount = unit_price - discount_amount + service_fee_amount, updated_at = now()
      WHERE order_id = $1 AND status <> 'REFUNDED' RETURNING id::text`, o.ID)
	if err != nil {
		return "", err
	}
	itemIDs, err := pgx.CollectRows(rows, pgx.RowTo[string])
	if err != nil {
		return "", err
	}
	if itemIDs == nil {
		itemIDs = []string{}
	}
	var refunded, total int64
	if err := tx.QueryRow(ctx, `UPDATE orders SET refunded_amount = least(total_amount, refunded_amount + $2)
      WHERE id = $1 RETURNING refunded_amount, total_amount`, o.ID, r.Amount).Scan(&refunded, &total); err != nil {
		return "", err
	}
	to, typ := orders.StatusRefunded, "order.refunded"
	if refunded < total {
		to, typ = orders.StatusPartiallyRefunded, "order.partially_refunded"
	}
	ok, err := orders.TransitionBy(ctx, tx, o.ID, []orders.Status{o.Status}, to, kindSaleCancelled, orders.ActorSystem,
		map[string]any{"refundId": r.ID})
	if err != nil {
		return "", err
	}
	if !ok {
		return "", fmt.Errorf("payments: order %s left %s under its lock", o.ID, o.Status)
	}
	return to, outbox.Add(ctx, tx, "order", o.ID, typ, map[string]any{"orderId": o.ID, "customerId": o.CustomerID,
		"showId": o.ShowID, "refundId": r.ID, "amount": orders.Money(r.Amount), "refundedAmount": orders.Money(refunded),
		"orderItemIds": itemIDs, "refundKind": r.Kind})
}

// refundProcessing keeps the refund PROCESSING and checks it again later.
func (s *Service) refundProcessing(ctx context.Context, r refundRow) error {
	if _, err := s.pool.Exec(ctx, `UPDATE refund SET status = 'PROCESSING', updated_at = now() WHERE id = $1
      AND status IN ('APPROVED','FAILED','PROCESSING')`, r.ID); err != nil {
		return err
	}
	return jobs.ErrRetryAt{At: time.Now().Add(refundRecheck)}
}

// refundManual hands the refund to staff (MANUAL_REQUIRED + incident REFUND_FAILED + refund.failed).
func (s *Service) refundManual(ctx context.Context, r refundRow, reason, code string) error {
	return pgx.BeginFunc(ctx, s.pool, func(tx pgx.Tx) error {
		// orders → refund: refund.failed and payment.incident_opened are keyed by the order (per-key order)
		if _, err := orders.LockOrder(ctx, tx, r.OrderID); err != nil {
			return err
		}
		tag, err := tx.Exec(ctx, `UPDATE refund SET status = 'MANUAL_REQUIRED', failure_reason = left($2, 500), handback_since = NULL, updated_at = now()
          WHERE id = $1 AND status IN ('APPROVED','FAILED','PROCESSING')`, r.ID, reason)
		if err != nil || tag.RowsAffected() == 0 {
			return err
		}
		if err := s.incident(ctx, tx, "REFUND_FAILED", orders.Order{ID: r.OrderID}, Attempt{ID: r.AttemptID},
			map[string]any{"refundId": r.ID, "reason": reason, "resultCode": code}); err != nil {
			return err
		}
		return outbox.Add(ctx, tx, "payment", r.OrderID, "refund.failed", map[string]any{"refundId": r.ID, "orderId": r.OrderID,
			"reason": reason, "permanent": true})
	})
}
