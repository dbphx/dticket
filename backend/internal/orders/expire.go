package orders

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
	"github.com/dticket/backend/internal/outbox"
	"github.com/dticket/backend/internal/pgerr"
)

// OnHoldExpiring results (02 §3.3).
const (
	ResultReleased    = "RELEASED"
	ResultSkipRelease = "SKIP_RELEASE"
)

const (
	// pendingQueryWindow: step (1) queries attempts PENDING for less than this (07 §6).
	pendingQueryWindow = 20 * time.Minute
	// queryTimeout bounds step (1)'s gateway query.
	queryTimeout = 3 * time.Second
	// sweepGrace: the sweeper takes holds expired longer than this without a live job (07 §6).
	sweepGrace = 5 * time.Second
	sweepBatch = 500
	// SweepPeriod is the sweeper's period.
	SweepPeriod = 30 * time.Second
)

type holdJob struct {
	HoldID  string `json:"holdId"`
	OrderID string `json:"orderId,omitempty"`
}

// Register adds the hold.expire handler, the inventory sweeper (07 §6) and the sale-cancellation consumer
// (07 §5.1, cancel_consumer.go) to a job runner.
func (s *Service) Register(r *jobs.Runner) {
	r.Handle(QueueHoldExpire, s.HandleHoldExpire, 30*time.Second, 8)
	r.Every("inventory.sweeper", SweepPeriod, func(ctx context.Context) error {
		_, err := s.Sweep(ctx)
		return err
	})
	r.Every(CancelConsumerName, CancelConsumerPeriod, func(ctx context.Context) error {
		_, err := s.ConsumeCancellations(ctx)
		return err
	})
}

// HandleHoldExpire is the hold.expire job handler: the processor of 07 §6. Idempotent and safe to run
// concurrently with itself, the sweeper, payments and cancel (all serialize on orders FOR UPDATE).
func (s *Service) HandleHoldExpire(ctx context.Context, payload json.RawMessage) error {
	var j holdJob
	if err := json.Unmarshal(payload, &j); err != nil {
		return fmt.Errorf("hold.expire: bad payload: %w", err)
	}
	if _, err := uuid.Parse(j.HoldID); err != nil {
		return fmt.Errorf("hold.expire: bad hold id %q", j.HoldID)
	}
	return s.processHold(ctx, j.HoldID)
}

// processHold: hold not ACTIVE → done; not yet expired (DB clock) → run again at expires_at + 2 s; else
// OnHoldExpiring.
func (s *Service) processHold(ctx context.Context, holdID string) error {
	var active, due bool
	var exp time.Time
	err := s.pool.QueryRow(ctx, `SELECT status = 'ACTIVE', expires_at <= now(), expires_at FROM hold WHERE id = $1`, holdID).
		Scan(&active, &due, &exp)
	if errors.Is(err, pgx.ErrNoRows) {
		return nil
	}
	if err != nil {
		return err
	}
	if !active {
		return nil
	}
	if !due {
		return jobs.ErrRetryAt{At: exp.Add(holdExpireDelay)}
	}
	_, err = s.OnHoldExpiring(ctx, holdID)
	return err
}

// OnHoldExpiring is the orders side of hold expiry (02 §3.3, 07 §6): (1) outside any tx, a PENDING attempt
// younger than 20 min is queried at the gateway (Payments; may pay the order); (2) in one tx under
// event → show → orders locks: an order no longer PENDING_PAYMENT is left alone (SKIP_RELEASE), a hold
// not yet expired (DB clock) returns jobs.ErrRetryAt{expires_at + 2 s}; else the attempts expired at the gateway go EXPIRED, the hold is released
// (EXPIRED), the order goes EXPIRED and order.expired is written (RELEASED).
func (s *Service) OnHoldExpiring(ctx context.Context, holdID string) (string, error) {
	orderID, showID, err := OrderOfHold(ctx, s.pool, holdID)
	if errors.Is(err, ErrNotFound) {
		return s.releaseOrphan(ctx, holdID)
	}
	if err != nil {
		return "", err
	}

	// (1)
	if s.Payments != nil {
		var pending bool
		if err := s.pool.QueryRow(ctx, `SELECT EXISTS (SELECT 1 FROM payment_attempt WHERE order_id = $1
            AND status = 'PENDING' AND created_at > now() - make_interval(secs => $2))`,
			orderID, pendingQueryWindow.Seconds()).Scan(&pending); err != nil {
			return "", err
		}
		if pending {
			qctx, cancel := context.WithTimeout(ctx, queryTimeout)
			err := s.Payments.QueryPending(qctx, orderID)
			cancel()
			if err != nil {
				// expire anyway: a payment that lands later takes the late path (payments.Apply)
				s.log.Warn("hold expiry: gateway query failed", "orderId", orderID, "err", err.Error())
			}
		}
	}

	// (2)
	return pgerr.TxRetry(ctx, s.pool, true, func(tx pgx.Tx) (string, error) {
		if _, err := catalog.LockForSale(ctx, tx, showID); err != nil && !errors.Is(err, catalog.ErrSalesClosed) {
			return "", err
		}
		o, err := LockOrder(ctx, tx, orderID)
		if err != nil {
			return "", err
		}
		if o.Status != StatusPendingPayment {
			return ResultSkipRelease, nil
		}
		var due bool
		var exp time.Time
		if err := tx.QueryRow(ctx, `SELECT expires_at <= now(), expires_at FROM hold WHERE id = $1`, holdID).Scan(&due, &exp); err != nil {
			return "", err
		}
		if !due {
			return "", jobs.ErrRetryAt{At: exp.Add(holdExpireDelay)}
		}
		// EXPIRED is not final for the gateway: payment.query, the return URL and the reconciliation keep asking
		// until a result is recorded (payments.Attempt.awaitsResult); a late success takes Apply's late path
		if _, err := tx.Exec(ctx, `UPDATE payment_attempt SET status = 'EXPIRED', updated_at = now()
          WHERE order_id = $1 AND status IN ('CREATED','PENDING') AND expires_at < now()`, orderID); err != nil {
			return "", err
		}
		if _, err := inventory.ReleaseHold(ctx, tx, holdID, ""); err != nil {
			return "", err
		}
		ok, err := Transition(ctx, tx, orderID, []Status{StatusPendingPayment}, StatusExpired, ReasonHoldExpired)
		if err != nil {
			return "", err
		}
		if !ok {
			return ResultSkipRelease, nil
		}
		if err := outbox.Add(ctx, tx, "order", orderID, "order.expired", map[string]any{
			"orderId": orderID, "customerId": o.CustomerID, "showId": o.ShowID, "reason": ReasonHoldExpired,
		}); err != nil {
			return "", err
		}
		return ResultReleased, nil
	})
}

// releaseOrphan releases an expired hold no order owns (never written by orders; a bug or a manual hold).
func (s *Service) releaseOrphan(ctx context.Context, holdID string) (string, error) {
	return pgerr.TxRetry(ctx, s.pool, true, func(tx pgx.Tx) (string, error) {
		var showID string
		if err := tx.QueryRow(ctx, `SELECT show_id::text FROM hold WHERE id = $1`, holdID).Scan(&showID); err != nil {
			if errors.Is(err, pgx.ErrNoRows) {
				return ResultSkipRelease, nil
			}
			return "", err
		}
		if _, err := catalog.LockForSale(ctx, tx, showID); err != nil && !errors.Is(err, catalog.ErrSalesClosed) {
			return "", err
		}
		ok, err := inventory.ReleaseHold(ctx, tx, holdID, "")
		if err != nil || !ok {
			return ResultSkipRelease, err
		}
		s.log.Warn("hold expiry: released a hold without an order", "holdId", holdID)
		return ResultReleased, nil
	})
}

// Sweep is the safety net of 07 §6: ACTIVE holds expired for more than 5 s with no pending hold.expire job
// (lost, or failed for good) go through the processor. Returns how many were processed without error.
func (s *Service) Sweep(ctx context.Context) (int, error) {
	rows, err := s.pool.Query(ctx, `SELECT h.id::text FROM hold h
      WHERE h.status = 'ACTIVE' AND h.expires_at < now() - make_interval(secs => $1)
        AND NOT EXISTS (SELECT 1 FROM job j WHERE j.dedupe_key = 'hold:' || h.id::text AND j.done_at IS NULL)
      ORDER BY h.expires_at LIMIT $2`, sweepGrace.Seconds(), sweepBatch)
	if err != nil {
		return 0, err
	}
	ids, err := pgx.CollectRows(rows, pgx.RowTo[string])
	if err != nil {
		return 0, err
	}
	n := 0
	var errs []error
	for _, id := range ids {
		if ctx.Err() != nil {
			break
		}
		if err := s.processHold(ctx, id); err != nil {
			var retry jobs.ErrRetryAt
			if !errors.As(err, &retry) {
				errs = append(errs, fmt.Errorf("hold %s: %w", id, err))
			}
			continue
		}
		n++
	}
	if len(ids) > 0 {
		s.log.Warn("inventory sweeper processed expired holds without a job", "found", len(ids), "processed", n)
	}
	return n, errors.Join(errs...)
}
