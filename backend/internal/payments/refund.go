package payments

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"

	"github.com/dticket/backend/internal/jobs"
	"github.com/dticket/backend/internal/orders"
	"github.com/dticket/backend/internal/outbox"
)

const (
	// maxRefundCalls: gateway refund calls before a refund goes MANUAL_REQUIRED (02 §6.2: retry ≤ 5).
	maxRefundCalls = 5
	// refundRecheck: a refund the gateway reports as processing is queried again after this (02 §6.3: +10m).
	refundRecheck = 10 * time.Minute
)

type refundRow struct {
	ID, OrderID, AttemptID, Kind, Status, Ref string
	Amount, AttemptAmount                     int64
	Calls                                     int
}

// HandleRefund is the refund.execute job (02 §6.2–§6.3) for the system refunds Apply creates (LATE_PAYMENT,
// DUPLICATE_PAYMENT, SALE_CANCELLED, and AMOUNT_MISMATCH once staff approve it). requestId = the refund's own
// ref, generated once. Before calling the gateway again after an earlier call (an error, a crash, a lost
// answer), the refund is queried at the gateway first, so money is never returned twice. Each call is
// claimed in its own committed UPDATE (attempt_count fencing) before the gateway is called.
//
// When the job's last attempt (job.max_attempts) still fails, a REFUND_STALLED incident makes the stuck
// refund visible (once per refund).
func (s *Service) HandleRefund(ctx context.Context, payload json.RawMessage) error {
	err := s.handleRefund(ctx, payload)
	var retry jobs.ErrRetryAt
	if err == nil || errors.As(err, &retry) {
		return err
	}
	var j refundJob
	if json.Unmarshal(payload, &j) == nil && j.RefundID != "" {
		s.refundStalled(ctx, j.RefundID, err)
	}
	return err
}

// refundStalled opens a REFUND_STALLED incident when the refund's job has used its last attempt.
func (s *Service) refundStalled(ctx context.Context, refundID string, cause error) {
	if _, err := uuid.Parse(refundID); err != nil {
		return
	}
	tag, err := s.pool.Exec(ctx, `INSERT INTO payment_incident (order_id, attempt_id, type, details)
      SELECT r.order_id, r.payment_attempt_id, 'REFUND_STALLED',
             jsonb_build_object('refundId', r.id::text, 'error', left($2, 500), 'attempts', j.attempts)
        FROM refund r JOIN job j ON j.dedupe_key = 'refund:' || r.id::text
       WHERE r.id = $1 AND j.attempts >= j.max_attempts AND r.status IN ('APPROVED','FAILED','PROCESSING')
         AND NOT EXISTS (SELECT 1 FROM payment_incident i WHERE i.type = 'REFUND_STALLED' AND i.details->>'refundId' = r.id::text)`,
		refundID, cause.Error())
	if err != nil {
		s.log.Error("refund.execute: stalled check failed", "refundId", refundID, "err", err.Error())
		return
	}
	if tag.RowsAffected() > 0 {
		s.log.Error("refund.execute: refund stalled, its job is out of attempts", "refundId", refundID, "err", cause.Error())
	}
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
        coalesce(r.provider_refund_ref, ''), r.amount, a.amount, r.attempt_count
      FROM refund r JOIN payment_attempt a ON a.id = r.payment_attempt_id WHERE r.id = $1`, j.RefundID).
		Scan(&r.ID, &r.OrderID, &r.AttemptID, &r.Kind, &r.Status, &r.Ref, &r.Amount, &r.AttemptAmount, &r.Calls)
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
		return s.refundManual(ctx, r, "gateway "+string(a.Provider)+" is not enabled", "")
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
		qr, err := p.QueryRefund(qctx, req)
		cancel()
		if err != nil {
			return fmt.Errorf("refund %s: query: %w", r.ID, err)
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
	res, cerr := p.Refund(cctx, req)
	cancel()
	if cerr != nil {
		if _, err := s.pool.Exec(ctx, `UPDATE refund SET status = 'FAILED', failure_reason = left($2, 500), updated_at = now()
          WHERE id = $1 AND status = 'PROCESSING'`, r.ID, cerr.Error()); err != nil {
			return err
		}
		return fmt.Errorf("refund %s: %w", r.ID, cerr)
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
	return fmt.Errorf("refund %s: gateway answered %s %s", r.ID, res.ResultCode, res.Message)
}

// refundSucceeded closes the refund and announces it (refund.completed). System refunds do not change the
// order (its refunded_amount counts only CUSTOMER / EVENT_CANCELLED refunds, 02 §4.4).
func (s *Service) refundSucceeded(ctx context.Context, r refundRow, res RefundResult) error {
	return pgx.BeginFunc(ctx, s.pool, func(tx pgx.Tx) error {
		tag, err := tx.Exec(ctx, `UPDATE refund SET status = 'SUCCEEDED', completed_at = now(), failure_reason = NULL,
            provider_refund_txn_id = coalesce($2, provider_refund_txn_id), updated_at = now()
          WHERE id = $1 AND status <> 'SUCCEEDED'`, r.ID, nonEmpty(res.ProviderRefundTxnID))
		if err != nil || tag.RowsAffected() == 0 {
			return err
		}
		s.log.Info("refund succeeded", "refundId", r.ID, "orderId", r.OrderID, "amount", r.Amount)
		return outbox.Add(ctx, tx, "payment", "refund.completed", map[string]any{"refundId": r.ID, "orderId": r.OrderID,
			"orderItemIds": []string{}, "kind": r.Kind, "amount": orders.Money(r.Amount), "completedAt": time.Now().UTC()})
	})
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
		tag, err := tx.Exec(ctx, `UPDATE refund SET status = 'MANUAL_REQUIRED', failure_reason = left($2, 500), updated_at = now()
          WHERE id = $1 AND status IN ('APPROVED','FAILED','PROCESSING')`, r.ID, reason)
		if err != nil || tag.RowsAffected() == 0 {
			return err
		}
		if err := s.incident(ctx, tx, "REFUND_FAILED", orders.Order{ID: r.OrderID}, Attempt{ID: r.AttemptID},
			map[string]any{"refundId": r.ID, "reason": reason, "resultCode": code}); err != nil {
			return err
		}
		return outbox.Add(ctx, tx, "payment", "refund.failed", map[string]any{"refundId": r.ID, "orderId": r.OrderID,
			"reason": reason, "permanent": true})
	})
}
