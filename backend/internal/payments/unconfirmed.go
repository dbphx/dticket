package payments

// PAYMENT_UNCONFIRMED (GO-API-127 P1, VNPay sandbox report B2). A buyer may have paid while every way we
// learn about it failed: the IPN was lost and the gateway's query API is down. The order then expires with the
// money taken. Before this, only R2 (daily, after 72 h) noticed.
//
// payments.unconfirmed runs every 5 minutes. An attempt still awaiting its result (Attempt.awaitsResult) whose
// hold expired more than UnconfirmedAfter ago (default 30 min, PAYMENT_UNCONFIRMED_AFTER) opens one
// PAYMENT_UNCONFIRMED incident: payment.incident_opened, metric dticket_payment_unconfirmed_total{provider}, and
// a WARN log with alert=P3 (a ticket for staff, not a page: during an outage of the gateway's API every
// abandoned checkout becomes one; the page is GATEWAY_API_DOWN, gateway_health.go). It is skipped when:
//   - the attempt is CREATED (the gateway call that makes its pay URL never finished: the buyer got no URL), or
//   - the gateway answered "nothing paid" after the expiry (notPaidPending: VNPay 91 / 01, MoMo 1000 / 42), or
//   - it already has one (unique index payment_incident_unconfirmed_once: exactly once per attempt).
// Any other answer still opens it: no answer at all (every query failed), or a pending code that may mean the
// money is in flight (VNPay 07, MoMo 7000 / 7002 / 9000, an unknown code).
// Only attempts created within the last 72 h are scanned (index pa_awaiting_result on created_at); older ones
// are R2's.
//
// Apply closes the incident (RESOLVED, details.resolution) when the result arrives: paid (on time, late, or
// refunded), failed, or a "nothing paid" answer after the expiry (a false alarm).

import (
	"context"
	"errors"
	"strconv"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/dticket/backend/internal/jobs"
	"github.com/dticket/backend/internal/orders"
	"github.com/dticket/backend/internal/outbox"
)

const (
	// UnconfirmedJob is the periodic task that opens PAYMENT_UNCONFIRMED incidents.
	UnconfirmedJob = "payments.unconfirmed"
	// DefaultUnconfirmedAfter: an attempt with no result this long after its hold expired is an incident.
	DefaultUnconfirmedAfter = 30 * time.Minute
	unconfirmedPeriod       = 5 * time.Minute
	unconfirmedBatch        = 200
)

// PaymentUnconfirmed counts PAYMENT_UNCONFIRMED incidents opened, per provider (dticket_payment_unconfirmed_total).
var PaymentUnconfirmed CounterVec

// unconfirmedSQL is the attempt test, shared by the scan and the insert. $1 = UnconfirmedAfter in seconds,
// $2 = the scan window on created_at (attemptStuckAfter) in seconds, $3 = notPaidPendingKeys.
const unconfirmedSQL = awaitingResultSQL + ` AND status <> 'CREATED' AND created_at > now() - make_interval(secs => $2)
  AND expires_at < now() - make_interval(secs => $1)
  AND NOT coalesce(last_queried_at > expires_at AND provider::text || ':' || pending_code = ANY($3::text[]), false)`

func (s *Service) unconfirmedAfter() time.Duration {
	if s.UnconfirmedAfter > 0 {
		return s.UnconfirmedAfter
	}
	return DefaultUnconfirmedAfter
}

// OpenUnconfirmed opens the PAYMENT_UNCONFIRMED incidents that are due and returns how many it opened.
func (s *Service) OpenUnconfirmed(ctx context.Context) (int, error) {
	args := []any{s.unconfirmedAfter().Seconds(), attemptStuckAfter.Seconds(), notPaidPendingKeys()}
	rows, err := s.pool.Query(ctx, `SELECT a.id::text, a.order_id::text FROM payment_attempt a
      WHERE `+unconfirmedSQL+`
        AND NOT EXISTS (SELECT 1 FROM payment_incident i WHERE i.attempt_id = a.id AND i.type = 'PAYMENT_UNCONFIRMED')
      ORDER BY a.expires_at LIMIT `+strconv.Itoa(unconfirmedBatch), args...)
	if err != nil {
		return 0, err
	}
	type cand struct{ attempt, order string }
	cands, err := pgx.CollectRows(rows, func(r pgx.CollectableRow) (cand, error) {
		var c cand
		return c, r.Scan(&c.attempt, &c.order)
	})
	if err != nil {
		return 0, err
	}
	opened := 0
	for _, c := range cands {
		ok, err := s.openUnconfirmed(ctx, c.attempt, c.order, args)
		if err != nil {
			return opened, err
		}
		if ok {
			opened++
		}
	}
	return opened, nil
}

// openUnconfirmed opens the incident of one attempt under its order lock (Apply writes results under the
// same lock, so a result committed meanwhile is seen and no incident opens).
func (s *Service) openUnconfirmed(ctx context.Context, attemptID, orderID string, args []any) (bool, error) {
	var id, provider, ref string
	var amount int64
	var expires time.Time
	err := pgx.BeginFunc(ctx, s.pool, func(tx pgx.Tx) error {
		if _, err := orders.LockOrder(ctx, tx, orderID); err != nil {
			return err
		}
		err := tx.QueryRow(ctx, `INSERT INTO payment_incident (order_id, attempt_id, type, details)
          SELECT a.order_id, a.id, 'PAYMENT_UNCONFIRMED', jsonb_build_object('provider', a.provider::text,
                 'providerRef', a.provider_ref, 'amount', a.amount, 'attemptStatus', a.status::text,
                 'expiresAt', a.expires_at, 'queryCount', a.query_count, 'lastQueriedAt', a.last_queried_at,
                 'pendingCode', a.pending_code, 'unconfirmedAfterSeconds', $1::float8)
            FROM payment_attempt a WHERE a.id = $4 AND `+unconfirmedSQL+`
          ON CONFLICT (attempt_id) WHERE type = 'PAYMENT_UNCONFIRMED' DO NOTHING
          RETURNING id::text, details->>'provider', details->>'providerRef', (details->>'amount')::bigint,
                    (details->>'expiresAt')::timestamptz`,
			append(args, attemptID)...).Scan(&id, &provider, &ref, &amount, &expires)
		if errors.Is(err, pgx.ErrNoRows) {
			return nil // a result arrived, or another run opened it
		}
		if err != nil {
			return err
		}
		return outbox.Add(ctx, tx, "payment", orderID, "payment.incident_opened",
			map[string]any{"incidentId": id, "type": "PAYMENT_UNCONFIRMED", "orderId": orderID})
	})
	if err != nil || id == "" {
		return false, err
	}
	PaymentUnconfirmed.Add(provider, 1)
	s.log.Warn("payments: payment unconfirmed: no gateway result after the hold expired, money may be taken",
		"alert", "P3", "incidentId", id, "type", "PAYMENT_UNCONFIRMED", "orderId", orderID, "attemptId", attemptID,
		"provider", provider, "providerRef", ref, "amount", amount, "expiredAt", expires.UTC())
	return true, nil
}

// resolveUnconfirmed closes the attempt's open PAYMENT_UNCONFIRMED incident in Apply's tx once the gateway's
// result is known: paid, failed, or "nothing paid" after the expiry. Attempts not yet expired cannot have one:
// the hot path (an IPN in time) skips the statement.
func (s *Service) resolveUnconfirmed(ctx context.Context, tx pgx.Tx, a Attempt, r VerifiedResult, out ApplyOutcome) error {
	if a.ID == "" || !s.now().After(a.ExpiresAt) {
		return nil
	}
	var result string
	switch {
	case r.Outcome == OutcomeSuccess:
		result = "PAID"
	case r.Outcome == OutcomeFailed:
		result = "FAILED"
	case r.Outcome == OutcomePending && isNotPaid(a.Provider, r.ResultCode):
		result = "NOT_PAID"
	default:
		return nil
	}
	tag, err := tx.Exec(ctx, `UPDATE payment_incident SET status = 'RESOLVED', resolved_at = now(), updated_at = now(),
        details = details || jsonb_build_object('resolution', jsonb_build_object('result', $2::text,
          'applyOutcome', $3::text, 'source', $4::text, 'resultCode', $5::text, 'resolvedBy', 'system'))
      WHERE attempt_id = $1 AND type = 'PAYMENT_UNCONFIRMED' AND status = 'OPEN'`,
		a.ID, result, string(out), r.Source, r.ResultCode)
	if err == nil && tag.RowsAffected() > 0 {
		s.log.Warn("payments: payment unconfirmed resolved", "attemptId", a.ID, "orderId", a.OrderID, "result", result,
			"applyOutcome", out, "source", r.Source)
	}
	return err
}

// isNotPaid: code is one of the gateway's pending codes that mean nothing was paid (notPaidPending).
func isNotPaid(m Method, code string) bool {
	for _, c := range notPaidPending[m] {
		if c == code {
			return true
		}
	}
	return false
}

// registerUnconfirmed adds payments.unconfirmed (every 5 minutes) to a runner.
func (s *Service) registerUnconfirmed(r *jobs.Runner) {
	r.Every(UnconfirmedJob, unconfirmedPeriod, func(ctx context.Context) error {
		_, err := s.OpenUnconfirmed(ctx)
		return err
	})
}
