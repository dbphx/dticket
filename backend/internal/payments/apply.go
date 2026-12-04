package payments

import (
	"context"
	"encoding/hex"
	"errors"
	"fmt"
	"log/slog"
	"strings"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/dticket/backend/internal/catalog"
	"github.com/dticket/backend/internal/idempotency"
	"github.com/dticket/backend/internal/inventory"
	"github.com/dticket/backend/internal/jobs"
	"github.com/dticket/backend/internal/orders"
	"github.com/dticket/backend/internal/outbox"
	"github.com/dticket/backend/internal/pgerr"
	"github.com/dticket/backend/internal/platform/auditlog"
)

// Service owns payment attempts, results and refunds. Build one per pool (request pool for the HTTP module,
// worker pool for the job runner), with the same providers.
type Service struct {
	pool      *pgxpool.Pool
	idem      *idempotency.Store
	log       *slog.Logger
	providers map[Method]Provider
	// TicketsInProcess (TICKETING_MODE=inprocess, the rollback of the ticketing extraction): markPaid also
	// queues tickets.issue in the ticketing schema in its tx, for the monolith's in-process ticketing runner.
	// Set before serving.
	TicketsInProcess bool
	// Risk evaluates PAYMENT_FANOUT after an order became PAID (async, best effort; nil = skipped). Set before
	// serving.
	Risk PaidHook
	// Sale is SALE_STATE_SOURCE: the rows the payment transactions lock first (zero value: commerce's sale
	// projection). Set before serving.
	Sale catalog.SaleSource
	// UnconfirmedAfter: PAYMENT_UNCONFIRMED_AFTER, how long after its hold expired an attempt with no gateway
	// result opens a PAYMENT_UNCONFIRMED incident (0 = DefaultUnconfirmedAfter, 30 min). Set before serving.
	UnconfirmedAfter time.Duration

	now    func() time.Time
	health *gatewayHealth
}

// PaidHook is told about an order that just became PAID (risk.Service.AfterPaid). It must not block.
type PaidHook interface {
	AfterPaid(ctx context.Context, orderID string)
}

var _ orders.PaymentQuerier = (*Service)(nil)

// NewService registers the enabled gateways (api.Config PAYMENT_METHODS decides which are built).
func NewService(pool *pgxpool.Pool, log *slog.Logger, providers ...Provider) *Service {
	if log == nil {
		log = slog.Default()
	}
	st := idempotency.NewStore(pool)
	st.Log = log
	s := &Service{pool: pool, idem: st, log: log, providers: map[Method]Provider{}, now: time.Now,
		health: newGatewayHealth()}
	for _, p := range providers {
		s.providers[p.Method()] = p
	}
	return s
}

// Provider returns the enabled gateway of m.
func (s *Service) Provider(m Method) (Provider, bool) {
	p, ok := s.providers[m]
	return p, ok
}

// Attempt statuses (attempt_status).
const (
	attemptCreated        = "CREATED"
	attemptPending        = "PENDING"
	attemptSucceeded      = "SUCCEEDED"
	attemptFailed         = "FAILED"
	attemptExpired        = "EXPIRED"
	attemptAmountMismatch = "AMOUNT_MISMATCH"
)

// Order history reasons written here.
const (
	reasonPaymentSucceeded = "PAYMENT_SUCCEEDED"
	reasonLateReheld       = "LATE_PAYMENT_REHELD"
	reasonSaleCancelled    = "SALE_CANCELLED"
	reasonTooManyFailures  = "PAYMENT_FAILED_REPEATEDLY"
)

// maxConsecutiveFailures FAILED attempts in a row cancel a PENDING_PAYMENT order (02 §3.2).
const maxConsecutiveFailures = 5

// Refund kinds created by Apply (refund_kind).
const (
	kindLatePayment      = "LATE_PAYMENT"
	kindDuplicatePayment = "DUPLICATE_PAYMENT"
	kindSaleCancelled    = "SALE_CANCELLED"
	kindAmountMismatch   = "AMOUNT_MISMATCH"
)

const attemptCols = `a.id::text, a.order_id::text, o.code, a.seq, a.provider::text, a.method, a.provider_ref,
  coalesce(a.provider_request_id, ''), coalesce(a.provider_txn_id, ''), a.amount, a.payment_fee_amount, a.status::text,
  coalesce(a.provider_created_at, a.created_at), coalesce(a.expires_at, a.created_at), coalesce(a.client_ip, ''),
  coalesce(a.pay_url, ''), coalesce(a.result_source, ''), a.handback_since IS NOT NULL`

func scanAttempt(row pgx.Row) (Attempt, error) {
	var a Attempt
	var prov string
	err := row.Scan(&a.ID, &a.OrderID, &a.OrderCode, &a.Seq, &prov, &a.Method, &a.ProviderRef, &a.ProviderRequestID,
		&a.ProviderTxnID, &a.Amount, &a.PaymentFee, &a.Status, &a.ProviderCreatedAt, &a.ExpiresAt, &a.ClientIP, &a.PayURL, &a.ResultSource, &a.HandedBack)
	a.Provider = Method(prov)
	return a, err
}

// loadAttempt reads an attempt by id (no lock).
func loadAttempt(ctx context.Context, q interface {
	QueryRow(context.Context, string, ...any) pgx.Row
}, id string) (Attempt, error) {
	return scanAttempt(q.QueryRow(ctx, `SELECT `+attemptCols+` FROM payment_attempt a JOIN orders o ON o.id = a.order_id
      WHERE a.id = $1`, id))
}

// dbSource is payment_attempt.result_source of a result source (a verified return is RETURN_QUERY).
func dbSource(src string) *string {
	var s string
	switch src {
	case SourceIPN, SourceQuery, SourceReconciliation:
		s = src
	case SourceReturn:
		s = "RETURN_QUERY"
	default:
		return nil
	}
	return &s
}

func nonEmpty(s string) *string {
	if s == "" {
		return nil
	}
	return &s
}

// Apply records one verified payment result exactly once (02 §4.1, 07 §3.3). It runs in one hot
// transaction taking event → show (FOR SHARE, Sale.LockForSale) → orders → payment_attempt (FOR
// UPDATE) → inventory → refund, retried on deadlock / lock timeout. The order lock serializes IPN, query,
// return, reconciliation, expiry and cancel of the same order; a SUCCEEDED attempt is final; order.paid is
// written only by the conditional transition to PAID. Paid money that cannot become a ticket always gets
// an automatic refund in the same tx. The customer's block status is not checked: an attempt's money is real.
func (s *Service) Apply(ctx context.Context, r VerifiedResult) (ApplyOutcome, error) {
	out, orderID, err := s.apply(ctx, r)
	if err == nil && (out == Applied || out == Late) && s.Risk != nil {
		s.Risk.AfterPaid(ctx, orderID) // after commit, never on the money tx
	}
	return out, err
}

func (s *Service) apply(ctx context.Context, r VerifiedResult) (ApplyOutcome, string, error) {
	var orderID, showID string
	err := s.pool.QueryRow(ctx, `SELECT a.order_id::text, o.show_id::text FROM payment_attempt a
      JOIN orders o ON o.id = a.order_id WHERE a.provider = $1::payment_provider AND a.provider_ref = $2`,
		string(r.Provider), r.ProviderRef).Scan(&orderID, &showID)
	if errors.Is(err, pgx.ErrNoRows) {
		s.log.Warn("payments: result for an unknown attempt", "provider", r.Provider, "ref", r.ProviderRef, "source", r.Source)
		return NotFound, "", nil
	}
	if err != nil {
		return "", "", err
	}
	var locked Attempt // the attempt as locked by the last run of applyTx
	applyTx := func(tx pgx.Tx) (ApplyOutcome, error) {
		sale, err := s.Sale.LockForSale(ctx, tx, showID) // 0. event, show FOR SHARE
		if err != nil && !errors.Is(err, catalog.ErrSalesClosed) {
			return "", err
		}
		o, err := orders.LockOrder(ctx, tx, orderID) // 1. orders FOR UPDATE
		if err != nil {
			return "", err
		}
		a, err := scanAttempt(tx.QueryRow(ctx, `SELECT `+attemptCols+` FROM payment_attempt a JOIN orders o ON o.id = a.order_id
          WHERE a.provider = $1::payment_provider AND a.provider_ref = $2 FOR UPDATE OF a`, string(r.Provider), r.ProviderRef)) // 2.
		if err != nil {
			return "", err
		}
		locked = a
		// the audit records of the request that brought this result (an IPN, a return) name its order and attempt
		auditlog.With(ctx, auditlog.KeyOrderID, a.OrderID)
		auditlog.With(ctx, auditlog.KeyAttemptID, a.ID)
		switch {
		case a.Status == attemptSucceeded:
			return Duplicate, nil
		case a.Status == attemptAmountMismatch:
			// final until staff resolve the incident: a later result (even with the right amount) never pays
			if r.Outcome == OutcomeSuccess {
				s.log.Warn("payments: result for an AMOUNT_MISMATCH attempt ignored", "attemptId", a.ID,
					"amount", r.Amount, "source", r.Source)
			}
			return Duplicate, nil
		case r.Outcome == OutcomePending:
			// the gateway's pending code, for R2 (notPaidPending); result_source stays NULL: still awaiting a result
			_, err := tx.Exec(ctx, `UPDATE payment_attempt SET pending_code = $2, last_queried_at = now(), updated_at = now()
              WHERE id = $1`, a.ID, nonEmpty(r.ResultCode))
			return Duplicate, err
		case r.Outcome == OutcomeFailed:
			return s.failed(ctx, tx, o, a, r)
		case r.Outcome != OutcomeSuccess:
			return "", fmt.Errorf("payments: unknown outcome %q", r.Outcome)
		case r.Amount != a.Amount:
			return s.amountMismatch(ctx, tx, o, a, r)
		}
		if _, err := tx.Exec(ctx, `UPDATE payment_attempt SET status = 'SUCCEEDED', succeeded_at = now(),
            provider_txn_id = coalesce($2, provider_txn_id), result_code = $3, result_message = $4, result_source = $5,
            payer_fingerprint = coalesce($6, payer_fingerprint), updated_at = now() WHERE id = $1`,
			a.ID, nonEmpty(r.ProviderTxnID), nonEmpty(r.ResultCode), nonEmpty(r.Message), dbSource(r.Source),
			nonEmpty(r.PayerFingerprint)); err != nil {
			return "", err
		}
		switch o.Status {
		case orders.StatusPendingPayment:
			if sale.Closed() { // the show / event was cancelled after the hold: never PAID
				return s.saleCancelled(ctx, tx, o, a)
			}
			ok := false
			if o.HoldID != nil {
				if ok, err = inventory.ConvertHoldToSold(ctx, tx, *o.HoldID, o.ID); err != nil { // 3. inventory
					return "", err
				}
			}
			if !ok { // a PENDING_PAYMENT order whose hold is gone: should not happen
				s.log.Error("payments: pending order without an active hold, taking the late path", "orderId", o.ID, "attemptId", a.ID)
				return s.late(ctx, tx, sale, o, a)
			}
			// 4. promotions: out of scope (no-op)
			if err := s.markPaid(ctx, tx, o, a, false); err != nil {
				return "", err
			}
			return Applied, nil
		case orders.StatusExpired:
			return s.late(ctx, tx, sale, o, a)
		case orders.StatusCancelled:
			return Refunded, s.autoRefund(ctx, tx, o, a, kindLatePayment, "payment after the order was cancelled")
		default: // PAID / FULFILLED / … by another attempt
			if err := s.incident(ctx, tx, "DUPLICATE_PAYMENT", o, a, map[string]any{"paidAttemptId": o.PaidAttemptID}); err != nil {
				return "", err
			}
			return Refunded, s.autoRefund(ctx, tx, o, a, kindDuplicatePayment, "order already paid by another attempt")
		}
	}
	out, err := pgerr.TxRetry(ctx, s.pool, true, func(tx pgx.Tx) (ApplyOutcome, error) {
		locked = Attempt{}
		out, err := applyTx(tx)
		if err != nil {
			return "", err
		}
		// a final result ends a hand-back too (whatever path brought it: IPN, return, query, reconciliation)
		if locked.HandedBack && r.Outcome != OutcomePending {
			if _, err := tx.Exec(ctx, `UPDATE payment_attempt SET handback_since = NULL WHERE id = $1`, locked.ID); err != nil {
				return "", err
			}
		}
		// a late result closes the attempt's PAYMENT_UNCONFIRMED incident, in the same tx (unconfirmed.go)
		return out, s.resolveUnconfirmed(ctx, tx, locked, r, out)
	})
	return out, orderID, err
}

// markPaid makes the order PAID by attempt a (PENDING_PAYMENT, or EXPIRED after Reacquire) and writes
// order.paid with the order snapshot — the only place it is written; the conditional transition succeeds
// once. Ticketing issues the tickets from it (TICKETING_MODE=service); with TicketsInProcess the paid order
// is also handed to the ticketing schema in this tx (tickets.issue queued at once).
func (s *Service) markPaid(ctx context.Context, tx pgx.Tx, o orders.Order, a Attempt, late bool) error {
	if _, err := tx.Exec(ctx, `UPDATE orders SET paid_attempt_id = $2, payment_fee_amount = $3, pricing_locked = true,
        total_amount = subtotal_amount - discount_amount + service_fee_amount + $3 WHERE id = $1`, o.ID, a.ID, a.PaymentFee); err != nil {
		return err
	}
	reason := reasonPaymentSucceeded
	if late {
		reason = reasonLateReheld
	}
	ok, err := orders.TransitionBy(ctx, tx, o.ID, []orders.Status{o.Status}, orders.StatusPaid, reason, orders.ActorProvider,
		map[string]any{"attemptId": a.ID})
	if err != nil {
		return err
	}
	if !ok {
		return fmt.Errorf("payments: order %s left %s under its lock", o.ID, o.Status)
	}
	// order.paid carries the order snapshot ticketing issues the tickets from (read here, in this tx, after the
	// total is final): this transition succeeds once, so it is written once
	snap, err := readSnapshot(ctx, tx, o.ID)
	if err != nil {
		return err
	}
	id, err := outbox.AddID(ctx, tx, "order", o.ID, "order.paid", orderPaid{OrderID: o.ID, CustomerID: o.CustomerID,
		AdmissionJti: o.AdmissionJti, ShowID: o.ShowID, EventID: o.EventID, Total: orders.Money(a.Amount), PaidAttemptID: a.ID,
		Late: late, Snapshot: snap})
	if err != nil || !s.TicketsInProcess {
		return err
	}
	return s.ticketsInProcess(ctx, tx, id, snap)
}

// failed records a FAILED result (02 §4.1): a final attempt is a duplicate; else the attempt goes FAILED and
// the 5th consecutive failure cancels a PENDING_PAYMENT order (its hold released).
func (s *Service) failed(ctx context.Context, tx pgx.Tx, o orders.Order, a Attempt, r VerifiedResult) (ApplyOutcome, error) {
	if a.Status == attemptExpired {
		// the gateway's final answer for an attempt whose hold expired first: the attempt stays EXPIRED, the
		// answer is recorded once (result_source set) so the query chain, the reconciliation sweep and R2 stop
		// asking about it
		_, err := tx.Exec(ctx, `UPDATE payment_attempt SET failed_at = coalesce(failed_at, now()),
            provider_txn_id = coalesce($2, provider_txn_id), result_code = $3, result_message = $4, result_source = $5,
            updated_at = now() WHERE id = $1 AND result_source IS NULL`, a.ID, nonEmpty(r.ProviderTxnID),
			nonEmpty(r.ResultCode), nonEmpty(r.Message), dbSource(r.Source))
		return Duplicate, err
	}
	if a.Status == attemptFailed || a.Status == attemptAmountMismatch {
		return Duplicate, nil
	}
	if _, err := tx.Exec(ctx, `UPDATE payment_attempt SET status = 'FAILED', failed_at = now(),
        provider_txn_id = coalesce($2, provider_txn_id), result_code = $3, result_message = $4, result_source = $5,
        updated_at = now() WHERE id = $1`, a.ID, nonEmpty(r.ProviderTxnID), nonEmpty(r.ResultCode), nonEmpty(r.Message),
		dbSource(r.Source)); err != nil {
		return "", err
	}
	if err := outbox.Add(ctx, tx, "payment", o.ID, "payment.attempt_failed", map[string]any{
		"orderId": o.ID, "attemptId": a.ID, "resultCode": r.ResultCode}); err != nil {
		return "", err
	}
	if o.Status != orders.StatusPendingPayment {
		return Failed, nil
	}
	var n int
	// a gateway create error (CREATE_ERROR) is not a payment failure: skipped, it neither counts nor breaks the run
	if err := tx.QueryRow(ctx, `SELECT count(*) FROM (SELECT status FROM payment_attempt WHERE order_id = $1
        AND result_code IS DISTINCT FROM 'CREATE_ERROR' ORDER BY seq DESC LIMIT $2) last WHERE status = 'FAILED'`,
		o.ID, maxConsecutiveFailures).Scan(&n); err != nil {
		return "", err
	}
	if n < maxConsecutiveFailures {
		return Failed, nil
	}
	if o.HoldID != nil {
		if _, err := inventory.ReleaseHold(ctx, tx, *o.HoldID, "PAYMENT_FAILED"); err != nil {
			return "", err
		}
	}
	if _, err := orders.Transition(ctx, tx, o.ID, []orders.Status{orders.StatusPendingPayment}, orders.StatusCancelled,
		reasonTooManyFailures); err != nil {
		return "", err
	}
	return Failed, outbox.Add(ctx, tx, "order", o.ID, "order.cancelled", map[string]any{
		"orderId": o.ID, "customerId": o.CustomerID, "showId": o.ShowID, "reason": reasonTooManyFailures})
}

// amountMismatch (02 §4.2, 07 §7): the attempt goes AMOUNT_MISMATCH, the order is unchanged, an incident is
// opened and a refund of what was received waits for staff approval (REQUESTED: never executed
// automatically). AMOUNT_MISMATCH is final for Apply: any later result for the attempt is a Duplicate.
func (s *Service) amountMismatch(ctx context.Context, tx pgx.Tx, o orders.Order, a Attempt, r VerifiedResult) (ApplyOutcome, error) {
	s.log.Error("payments: amount mismatch", "attemptId", a.ID, "expected", a.Amount, "received", r.Amount, "source", r.Source)
	if _, err := tx.Exec(ctx, `UPDATE payment_attempt SET status = 'AMOUNT_MISMATCH', provider_txn_id = coalesce($2, provider_txn_id),
        result_code = $3, result_message = $4, result_source = $5, updated_at = now() WHERE id = $1`,
		a.ID, nonEmpty(r.ProviderTxnID), nonEmpty(r.ResultCode), nonEmpty(r.Message), dbSource(r.Source)); err != nil {
		return "", err
	}
	if err := s.incident(ctx, tx, "AMOUNT_MISMATCH", o, a, map[string]any{
		"expected": a.Amount, "received": r.Amount, "source": r.Source, "providerTxnId": r.ProviderTxnID}); err != nil {
		return "", err
	}
	if r.Amount > 0 {
		if _, err := insertRefund(ctx, tx, o, a, kindAmountMismatch, "REQUESTED", r.Amount,
			fmt.Sprintf("received %d instead of %d", r.Amount, a.Amount)); err != nil {
			return "", err
		}
	}
	return AmountMismatch, nil
}

// late is the late-payment branch (02 §4.4, 07 §7): unless the show started or the sale was cancelled, the
// order's items are reacquired (all or nothing, capacity still checked) and the order goes PAID; otherwise
// it keeps its status and the money is refunded automatically (LATE_PAYMENT).
func (s *Service) late(ctx context.Context, tx pgx.Tx, sale catalog.SaleState, o orders.Order, a Attempt) (ApplyOutcome, error) {
	// GO-API-124 F4 (W5): one admission, one purchase. While the admission of this expired order already has
	// another live order (orders_one_live_per_admission), the order is not revived: refunded as a late payment
	// without inventory, reason ADMISSION_USED.
	var used bool
	if err := tx.QueryRow(ctx, `SELECT EXISTS (SELECT 1 FROM orders o2, orders o1 WHERE o1.id = $1
        AND o1.admission_jti IS NOT NULL AND o2.admission_jti = o1.admission_jti AND o2.id <> o1.id
        AND o2.status NOT IN ('EXPIRED', 'CANCELLED') AND NOT o2.admission_dup)`, o.ID).Scan(&used); err != nil {
		return "", err
	}
	// used: skip the reacquire, fall through to the refund below (one incident / refund / outbox path)
	if !used && !sale.Closed() && !sale.Started { // starts_at read under the sale lock (SaleSource)
		rows, err := tx.Query(ctx, `SELECT ticket_type_id::text, show_seat_id::text FROM order_item WHERE order_id = $1 ORDER BY id`, o.ID)
		if err != nil {
			return "", err
		}
		items, err := pgx.CollectRows(rows, func(r pgx.CollectableRow) (inventory.ReacquireItem, error) {
			var it inventory.ReacquireItem
			return it, r.Scan(&it.TicketTypeID, &it.ShowSeatID)
		})
		if err != nil {
			return "", err
		}
		// the revive may still meet a new order of the same admission that committed after the check above
		// (orders_one_live_per_admission, 23505 in markPaid): undo the revive to this savepoint and refund
		if _, err := tx.Exec(ctx, `SAVEPOINT late_revive`); err != nil {
			return "", err
		}
		ok, err := inventory.Reacquire(ctx, tx, o.ShowID, o.ID, o.CustomerID, items)
		if err != nil {
			if _, refused := inventory.AsError(err); !refused {
				return "", err
			}
			// a CHECK caught an oversell (SOLD_OUT): undo Reacquire's partial work, then refund
			if _, err := tx.Exec(ctx, `ROLLBACK TO SAVEPOINT inv_reacquire`); err != nil {
				return "", err
			}
			ok = false
		}
		if ok {
			err := s.markPaid(ctx, tx, o, a, true)
			if err == nil {
				return Late, nil
			}
			if !pgerr.Is(err, "23505", "orders_one_live_per_admission") {
				return "", err
			}
			if _, err := tx.Exec(ctx, `ROLLBACK TO SAVEPOINT late_revive`); err != nil {
				return "", err
			}
			used = true
		}
	}
	details := map[string]any{"orderStatus": o.Status, "showStarted": sale.Started, "saleClosed": sale.Closed()}
	if used {
		details["reason"] = "ADMISSION_USED"
	}
	if err := s.incident(ctx, tx, "LATE_PAYMENT_NO_INVENTORY", o, a, details); err != nil {
		return "", err
	}
	if err := s.autoRefund(ctx, tx, o, a, kindLatePayment, "late payment: the tickets could not be reacquired"); err != nil {
		return "", err
	}
	return Refunded, outbox.Add(ctx, tx, "order", o.ID, "order.late_payment_refunded", map[string]any{
		"orderId": o.ID, "customerId": o.CustomerID, "attemptId": a.ID, "amount": orders.Money(a.Amount)})
}

// saleCancelled: a payment for a PENDING_PAYMENT order of a cancelled show / event (07 §3.3, C1): release
// the hold, cancel the order, refund automatically.
func (s *Service) saleCancelled(ctx context.Context, tx pgx.Tx, o orders.Order, a Attempt) (ApplyOutcome, error) {
	if o.HoldID != nil {
		if _, err := inventory.ReleaseHold(ctx, tx, *o.HoldID, "SHOW_CANCELLED"); err != nil {
			return "", err
		}
	}
	if _, err := orders.Transition(ctx, tx, o.ID, []orders.Status{orders.StatusPendingPayment}, orders.StatusCancelled,
		reasonSaleCancelled); err != nil {
		return "", err
	}
	if err := outbox.Add(ctx, tx, "order", o.ID, "order.cancelled", map[string]any{
		"orderId": o.ID, "customerId": o.CustomerID, "showId": o.ShowID, "reason": reasonSaleCancelled}); err != nil {
		return "", err
	}
	return Refunded, s.autoRefund(ctx, tx, o, a, kindSaleCancelled, "the show or event was cancelled")
}

// refundRef is the gateway request id of a refund: its id without dashes (32 chars: VNPay's vnp_RequestId
// limit, a valid MoMo orderId).
func refundRef(id uuid.UUID) string { return hex.EncodeToString(id[:]) }

// insertRefund inserts a system refund unless the attempt already has one of this kind (refund_auto_uq);
// "" when it existed.
func insertRefund(ctx context.Context, tx pgx.Tx, o orders.Order, a Attempt, kind, status string, amount int64, reason string) (string, error) {
	id, err := uuid.NewV7()
	if err != nil {
		return "", err
	}
	var got string
	err = tx.QueryRow(ctx, `INSERT INTO refund (id, order_id, payment_attempt_id, kind, status, method, amount, reason,
        provider_refund_ref, source, approved_at)
      VALUES ($1, $2, $3, $4::refund_kind, $5::refund_status, 'PROVIDER_API', $6, $7, $8, 'SYSTEM',
              CASE WHEN $5 = 'APPROVED' THEN now() END)
      ON CONFLICT (payment_attempt_id, kind)
        WHERE kind IN ('LATE_PAYMENT','DUPLICATE_PAYMENT','SALE_CANCELLED','AMOUNT_MISMATCH') AND status <> 'REJECTED'
      DO NOTHING RETURNING id::text`, id, o.ID, a.ID, kind, status, amount, reason, refundRef(id)).Scan(&got)
	if errors.Is(err, pgx.ErrNoRows) {
		return "", nil
	}
	return got, err
}

// autoRefund approves a refund of the whole attempt (LATE_PAYMENT / DUPLICATE_PAYMENT / SALE_CANCELLED, 02 §6.1)
// and schedules refund.execute. Idempotent per (attempt, kind).
func (s *Service) autoRefund(ctx context.Context, tx pgx.Tx, o orders.Order, a Attempt, kind, reason string) error {
	id, err := insertRefund(ctx, tx, o, a, kind, "APPROVED", a.Amount, reason)
	if err != nil || id == "" {
		return err
	}
	s.log.Warn("payments: automatic refund", "refundId", id, "kind", kind, "orderId", o.ID, "attemptId", a.ID, "amount", a.Amount)
	if err := jobs.Enqueue(ctx, tx, QueueRefund, "refund:"+id, refundJob{RefundID: id}, time.Now()); err != nil {
		return err
	}
	return outbox.Add(ctx, tx, "payment", o.ID, "refund.approved", map[string]any{
		"refundId": id, "orderId": o.ID, "orderItemIds": []string{}, "kind": kind, "voidReason": "REFUND",
		"amount": orders.Money(a.Amount)})
}

// incident opens a payment_incident (02 §1.8) and announces it (payment.incident_opened → alerting).
func (s *Service) incident(ctx context.Context, tx pgx.Tx, typ string, o orders.Order, a Attempt, details map[string]any) error {
	var id string
	if err := tx.QueryRow(ctx, `INSERT INTO payment_incident (order_id, attempt_id, type, details) VALUES ($1, $2, $3, $4)
      RETURNING id::text`, nonEmpty(o.ID), nonEmpty(a.ID), typ, details).Scan(&id); err != nil {
		return err
	}
	s.log.Error("payments: incident opened", "incidentId", id, "type", typ, "orderId", o.ID, "attemptId", a.ID)
	key := o.ID
	if key == "" { // an incident without an order (never written today): keyed by itself
		key = id
	}
	return outbox.Add(ctx, tx, "payment", key, "payment.incident_opened", map[string]any{"incidentId": id, "type": typ, "orderId": o.ID})
}

// moneyInvariants are 07 §7 M1–M3: every query must return no row.
var moneyInvariants = []struct{ name, sql string }{
	{"M1 paid order without its SUCCEEDED attempt", `SELECT o.id::text FROM orders o
      WHERE o.status IN ('PAID','FULFILLED','PARTIALLY_REFUNDED','REFUNDED')
        AND NOT EXISTS (SELECT 1 FROM payment_attempt a WHERE a.id = o.paid_attempt_id AND a.status = 'SUCCEEDED')`},
	{"M2 extra SUCCEEDED attempt without a refund", `SELECT a.id::text FROM payment_attempt a JOIN orders o ON o.id = a.order_id
      WHERE a.status = 'SUCCEEDED' AND a.id IS DISTINCT FROM o.paid_attempt_id
        AND NOT EXISTS (SELECT 1 FROM refund r WHERE r.payment_attempt_id = a.id)`},
	// M3: money without ticket — a SUCCEEDED attempt whose order is not paid (EXPIRED / CANCELLED, or still
	// PENDING_PAYMENT: Apply never leaves it so) must have a live refund (not REJECTED); an order paid again
	// late is PAID and no longer matches.
	{"M3 money without ticket", `SELECT a.id::text FROM payment_attempt a JOIN orders o ON o.id = a.order_id
      WHERE a.status = 'SUCCEEDED' AND o.status IN ('PENDING_PAYMENT','EXPIRED','CANCELLED')
        AND NOT EXISTS (SELECT 1 FROM refund r WHERE r.payment_attempt_id = a.id AND r.status <> 'REJECTED')`},
}

// CheckMoneyInvariants runs M1–M3 (07 §7) and returns every offending row (empty = healthy). Run it in a
// REPEATABLE READ tx for one snapshot.
func CheckMoneyInvariants(ctx context.Context, q interface {
	Query(context.Context, string, ...any) (pgx.Rows, error)
}) ([]inventory.Violation, error) {
	var out []inventory.Violation
	for _, inv := range moneyInvariants {
		rows, err := q.Query(ctx, inv.sql)
		if err != nil {
			return nil, fmt.Errorf("invariant %s: %w", inv.name, err)
		}
		refs, err := pgx.CollectRows(rows, pgx.RowTo[string])
		if err != nil {
			return nil, fmt.Errorf("invariant %s: %w", inv.name, err)
		}
		for _, r := range refs {
			out = append(out, inventory.Violation{Invariant: inv.name, Ref: r})
		}
	}
	return out, nil
}

// trimRef bounds a provider reference read from an untrusted callback before it is logged / stored.
func trimRef(s string) string {
	s = strings.TrimSpace(s)
	if len(s) > 64 {
		s = s[:64]
	}
	return jsonbText(s)
}
