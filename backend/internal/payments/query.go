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
)

// Job queues (07 §4.4).
const (
	QueueQuery  = "payment.query"
	QueueRefund = orders.QueueRefund // "refund.execute"; the orders cancel consumer enqueues it too
)

// queryOffsets: the n-th payment.query of an attempt runs at created_at + queryOffsets[n-1] (02 §4.2: +2m,
// +5m, +15m, then +60m; after that the daily reconciliation takes over).
var queryOffsets = []time.Duration{2 * time.Minute, 5 * time.Minute, 15 * time.Minute, 60 * time.Minute}

type queryJob struct {
	AttemptID string `json:"attemptId"`
	N         int    `json:"n"`
}

type refundJob struct {
	RefundID string `json:"refundId"`
}

// Register adds the payment.query and refund.execute handlers, the daily reconciliation and the hourly
// inventory invariant check (reconcile.go) to a job runner. Leases outlast a gateway call (gatewayTimeout)
// plus the Apply transaction.
func (s *Service) Register(r *jobs.Runner) {
	r.Handle(QueueQuery, s.HandleQuery, time.Minute, 8)
	r.Handle(QueueRefund, s.HandleRefund, time.Minute, 4)
	s.RegisterReconcile(r)
}

// HandleQuery is the payment.query job (02 §4.3): an attempt with a final result is done; else (CREATED /
// PENDING, or EXPIRED by the hold expiry without a gateway result: awaitsResult) the gateway is queried and the
// result applied (source QUERY; a success on an EXPIRED attempt takes Apply's late path); a still pending
// attempt chains the next query (+5m, +15m, +60m).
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
		return nil
	}
	res, err := s.query(ctx, a)
	var notHere errGatewayNotHere
	if errors.As(err, &notHere) { // leave the job to a worker that has the gateway
		s.log.Warn("payment.query: gateway not enabled in this process, job left to another worker", "attemptId", a.ID,
			"provider", a.Provider, "retryIn", missingGatewayRetry.String())
		return jobs.ErrRetryAt{At: time.Now().Add(missingGatewayRetry)}
	}
	if err != nil {
		return err
	}
	if _, err := s.pool.Exec(ctx, `UPDATE payment_attempt SET query_count = query_count + 1, last_queried_at = now(),
        updated_at = now() WHERE id = $1`, a.ID); err != nil {
		return err
	}
	if res.Outcome != OutcomePending || j.N < 1 || j.N >= len(queryOffsets) {
		return nil
	}
	return pgx.BeginFunc(ctx, s.pool, func(tx pgx.Tx) error {
		var created time.Time
		if err := tx.QueryRow(ctx, `SELECT created_at FROM payment_attempt WHERE id = $1`, a.ID).Scan(&created); err != nil {
			return err
		}
		next := j.N + 1
		return jobs.Enqueue(ctx, tx, QueueQuery, fmt.Sprintf("%s:%d", a.ID, next), queryJob{AttemptID: a.ID, N: next},
			created.Add(queryOffsets[next-1]))
	})
}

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
	res, err := p.Query(qctx, a)
	cancel()
	if err != nil {
		return "", VerifiedResult{}, fmt.Errorf("query %s: %w", a.ID, err)
	}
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
