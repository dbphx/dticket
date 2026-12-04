package payments

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"math/rand/v2"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"

	"github.com/dticket/backend/internal/jobs"
	"github.com/dticket/backend/internal/orders"
)

// Job queues (07 §4.4).
const (
	QueueQuery  = "payment.query"
	QueueRefund = orders.QueueRefund // "refund.execute"; the orders cancel consumer enqueues it too
)

// queryOffsets: the n-th payment.query of an attempt runs at created_at + queryOffsets[n-1]: +2m, +5m, +15m,
// +60m (02 §4.2), then the tail, every hour from +2h to +24h (GO-API-127). After +24h the daily
// reconciliation (the D-1 / D-2 sweep) takes over.
var queryOffsets = func() []time.Duration {
	out := []time.Duration{2 * time.Minute, 5 * time.Minute, 15 * time.Minute, 60 * time.Minute}
	for h := 2; h <= 24; h++ {
		out = append(out, time.Duration(h)*time.Hour)
	}
	return out
}()

// queryTailFrom: queries after this one (+60m) form the hourly tail. A pending answer chains the next query
// only while the money may still be in flight: the tail stops once the attempt expired and its gateway said
// "nothing paid" (notPaidPending). A gateway error always chains the next query.
const queryTailFrom = 4

// queryTailJitter spreads each hourly tail query over [offset, offset+queryTailJitter).
const queryTailJitter = 5 * time.Minute

type queryJob struct {
	AttemptID string `json:"attemptId"`
	N         int    `json:"n"`
}

type refundJob struct {
	RefundID string `json:"refundId"`
}

// Register adds the payment.query and refund.execute handlers, the daily reconciliation and the hourly
// inventory invariant check (reconcile.go) and the PAYMENT_UNCONFIRMED check (unconfirmed.go) to a job runner. Leases outlast a gateway call (gatewayTimeout)
// plus the Apply transaction.
func (s *Service) Register(r *jobs.Runner) {
	r.Handle(QueueQuery, s.HandleQuery, time.Minute, 8)
	r.Handle(QueueRefund, s.HandleRefund, time.Minute, 4)
	s.RegisterReconcile(r)
	s.registerUnconfirmed(r)
	s.registerGatewayAlerts(r)
}

// HandleQuery is the payment.query job (02 §4.3): an attempt with a final result is done; else (CREATED /
// PENDING, or EXPIRED by the hold expiry without a gateway result: awaitsResult) the gateway is queried and the
// result applied (source QUERY; a success on an EXPIRED attempt takes Apply's late path); a still pending
// attempt chains the next query (queryOffsets).
//
// A gateway that is unreachable or answers an error (GO-API-127, sandbox report B2) does not fail the job:
// the failure is logged and counted (dticket_payment_gateway_errors_total) and the next query of the schedule
// is queued anyway, so the schedule is never lost. Only a database error fails the job (the runner retries it);
// a lost result is still caught by PAYMENT_UNCONFIRMED (unconfirmed.go).
// Idempotent and safe concurrently (Apply serializes on the order).
func (s *Service) HandleQuery(ctx context.Context, payload json.RawMessage) error {
	var j queryJob
	if err := json.Unmarshal(payload, &j); err != nil {
		return fmt.Errorf("payment.query: bad payload: %w", err)
	}
	if _, err := uuid.Parse(j.AttemptID); err != nil {
		return fmt.Errorf("payment.query: bad attempt id %q", j.AttemptID)
	}
	a, err := loadAttempt(ctx, s.pool, j.AttemptID)
	if errors.Is(err, pgx.ErrNoRows) {
		return nil
	}
	if err != nil {
		return err
	}
	if !a.awaitsResult() {
		if a.HandedBack { // its result came another way (IPN, return): the hand-back is over
			s.clearAttemptHandback(ctx, a)
		}
		return nil
	}
	res, err := s.query(ctx, a)
	var notHere errGatewayNotHere
	if errors.As(err, &notHere) { // leave the job to a worker that has the gateway
		age, herr := s.handBack(ctx, "payment_attempt", a.ID, a.Provider, "query")
		if herr != nil {
			return herr
		}
		if age >= handbackAlertAfter {
			s.openGatewayIncident(ctx, "GATEWAY_NO_WORKER", a.Provider, map[string]any{"attemptId": a.ID,
				"handedBackForSeconds": int(age.Seconds())})
		}
		return jobs.ErrRetryAt{At: time.Now().Add(missingGatewayRetry)}
	}
	if a.HandedBack { // this worker has the gateway: the hand-back is over
		s.clearAttemptHandback(ctx, a)
	}
	var gw gatewayFailure
	switch {
	case errors.As(err, &gw):
		s.gatewayFailed(ctx, a.Provider, "query", err)
		s.log.Warn("payment.query: gateway error, the next query stays scheduled", "attemptId", a.ID,
			"provider", a.Provider, "n", j.N, "err", err.Error())
	case err != nil:
		return err
	default:
		if _, err := s.pool.Exec(ctx, `UPDATE payment_attempt SET query_count = query_count + 1, last_queried_at = now(),
            updated_at = now() WHERE id = $1`, a.ID); err != nil {
			return err
		}
	}
	if !s.chainQuery(j.N, a, res, gw.err != nil) {
		return nil
	}
	return pgx.BeginFunc(ctx, s.pool, func(tx pgx.Tx) error {
		var created time.Time
		if err := tx.QueryRow(ctx, `SELECT created_at FROM payment_attempt WHERE id = $1`, a.ID).Scan(&created); err != nil {
			return err
		}
		next := j.N + 1
		at := created.Add(queryOffsets[next-1])
		if next > queryTailFrom { // spread the hourly tail: an outage's backlog does not hit the gateway in one burst
			at = at.Add(rand.N(queryTailJitter))
		}
		return jobs.Enqueue(ctx, tx, QueueQuery, fmt.Sprintf("%s:%d", a.ID, next), queryJob{AttemptID: a.ID, N: next}, at)
	})
}

// chainQuery: whether query n (of attempt a, answered res, or failed at the gateway) queues query n+1.
func (s *Service) chainQuery(n int, a Attempt, res VerifiedResult, gatewayErr bool) bool {
	switch {
	case n < 1 || n >= len(queryOffsets):
		return false // a job without a step, or the end of the schedule (the reconciliation takes over)
	case gatewayErr:
		return true
	case res.Outcome != OutcomePending:
		return false
	case n < queryTailFrom:
		return true
	}
	// the hourly tail: stop once the gateway said "nothing paid" for an attempt past its expiry
	return !(s.now().After(a.ExpiresAt) && isNotPaid(a.Provider, res.ResultCode))
}

// gatewayFailure: the gateway call itself failed (unreachable, timeout, an error answer, a response that does
// not verify): not a database error. The payment.query chain goes on after it.
type gatewayFailure struct{ err error }

func (g gatewayFailure) Error() string { return g.err.Error() }
func (g gatewayFailure) Unwrap() error { return g.err }

// clearAttemptHandback removes a's hand-back mark and closes GATEWAY_NO_WORKER if nothing of the gateway is
// handed back any more (best effort: logged, never fails the job).
func (s *Service) clearAttemptHandback(ctx context.Context, a Attempt) {
	if _, err := s.pool.Exec(ctx, `UPDATE payment_attempt SET handback_since = NULL WHERE id = $1`, a.ID); err != nil {
		s.log.Warn("payment.query: hand-back mark not cleared", "attemptId", a.ID, "err", err.Error())
		return
	}
	s.closeNoWorkerIfClear(ctx, a.Provider)
}

func isBadSignature(err error) bool { return errors.Is(err, ErrBadSignature) }

func isNoRows(err error) bool { return errors.Is(err, pgx.ErrNoRows) }

// query asks the attempt's gateway and applies the answer; it returns the gateway's result.
func (s *Service) query(ctx context.Context, a Attempt) (VerifiedResult, error) {
	_, res, err := s.queryAs(ctx, a, SourceQuery)
	return res, err
}

// queryAs asks the attempt's gateway and applies the answer as source (QUERY or RECONCILIATION).
func (s *Service) queryAs(ctx context.Context, a Attempt, source string) (ApplyOutcome, VerifiedResult, error) {
	p, ok := s.providers[a.Provider]
	if !ok {
		if knownProvider(a.Provider) {
			return "", VerifiedResult{}, errGatewayNotHere{a.Provider}
		}
		return "", VerifiedResult{}, fmt.Errorf("payments: no adapter for gateway %s of attempt %s", a.Provider, a.ID)
	}
	qctx, cancel := context.WithTimeout(ctx, gatewayTimeout)
	res, err := auditedQuery(qctx, p, a)
	cancel()
	if err != nil {
		return "", VerifiedResult{}, gatewayFailure{fmt.Errorf("query %s: %w", a.ID, err)}
	}
	s.gatewayOK(ctx, a.Provider)
	res.Provider, res.ProviderRef, res.Source = a.Provider, a.ProviderRef, source
	out, err := s.Apply(ctx, res)
	if err != nil {
		return "", VerifiedResult{}, err
	}
	return out, res, nil
}

// QueryPending implements orders.PaymentQuerier (step (1) of hold expiry, 07 §6): every CREATED / PENDING
// attempt of the order is queried and its result applied. The first error is returned after trying all.
func (s *Service) QueryPending(ctx context.Context, orderID string) error {
	rows, err := s.pool.Query(ctx, `SELECT a.id::text FROM payment_attempt a WHERE a.order_id = $1
      AND a.status IN ('CREATED','PENDING') ORDER BY a.seq`, orderID)
	if err != nil {
		return err
	}
	ids, err := pgx.CollectRows(rows, pgx.RowTo[string])
	if err != nil {
		return err
	}
	var first error
	for _, id := range ids {
		a, err := loadAttempt(ctx, s.pool, id)
		if err == nil {
			_, err = s.query(ctx, a)
		}
		if err != nil && first == nil {
			first = err
		}
	}
	return first
}
