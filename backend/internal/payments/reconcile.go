package payments

// Daily reconciliation (02 §4.5, 07 §7) and the hourly inventory invariant check (01 §8.3).
//
// payments.reconcile runs every hour (jobs.Runner.EveryMax, lease 1 h) and does its work once per day, on
// the first run in [03:00, 09:00) Asia/Ho_Chi_Minh (outside that window it does nothing: a day whose window
// was missed entirely is not reconciled late, during selling hours). The once-per-day marker is a row of the job table with dedupe_key
// reconcile:<yyyy-mm-dd> (that day's date in Vietnam), inserted already done (done_at = now(), queue
// payments.reconcile, which has no handler: it is never claimed; the runner's cleanup deletes it after 7
// days). The marker is written after a complete run, so a run that fails is tried again the next hour;
// the task's lease (periodic_lease) keeps two instances from running it at once, and the second instance
// sees the marker. Every step is idempotent anyway (Apply is exactly once, the checks only read).
//
// A run: (1) QUERY_SWEEP — every attempt created on D-1 or D-2 that is still CREATED / PENDING, or EXPIRED
// without a gateway result (Attempt.awaitsResult), is queried at its gateway and the answer applied with
// source RECONCILIATION (a success on an EXPIRED attempt takes Apply's late path); (2) on one REPEATABLE READ snapshot, the
// inventory invariants I1–I4, I6 (inventory.CheckInvariants), the money invariants M1–M3
// (CheckMoneyInvariants), R1 (refunds stuck > 24 h) and R2 (attempts > 72 h whose gateway result was never obtained, or whose gateway still reports money debited / in flight). A violation is logged at ERROR with alert=P1 and
// counted in ReconcileViolations (metric dticket_reconcile_violations_total{check}). The settlement-file import
// (02 §4.5 step 2) is out of scope.

import (
	"context"
	"fmt"
	"sync"
	"sync/atomic"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/dticket/backend/internal/inventory"
	"github.com/dticket/backend/internal/jobs"
)

const (
	// ReconcileJob is the periodic task and the marker rows' queue.
	ReconcileJob = "payments.reconcile"
	// InvariantsJob is the hourly inventory invariant check.
	InvariantsJob = "inventory.invariants"
	// reconcileHour, reconcileUntilHour: the daily run starts in [03:00, 09:00), Vietnam time.
	reconcileHour      = 3
	reconcileUntilHour = 9
	// reconcileMaxRun bounds one daily run (its lease; the run's ctx is cancelled after it).
	reconcileMaxRun = time.Hour
	// refundStuckAfter: R1 flags a refund APPROVED / PROCESSING / FAILED unchanged for longer.
	refundStuckAfter = 24 * time.Hour
	// attemptStuckAfter: R2 flags an attempt still awaiting its result after this (the sweep covers 48 h).
	attemptStuckAfter = 72 * time.Hour
	// maxLoggedPerCheck bounds the ERROR lines per check and run (the count is always logged).
	maxLoggedPerCheck = 20
)

// VN is Asia/Ho_Chi_Minh (UTC+7, no DST): the business day of the reconciliation.
var VN = func() *time.Location {
	if l, err := time.LoadLocation("Asia/Ho_Chi_Minh"); err == nil {
		return l
	}
	return time.FixedZone("ICT", 7*3600)
}()

// CounterVec is a labelled counter, exported as dticket_reconcile_violations_total (metrics.go).
type CounterVec struct{ m sync.Map }

// Add adds n to the counter of label.
func (c *CounterVec) Add(label string, n int64) {
	v, _ := c.m.LoadOrStore(label, new(atomic.Int64))
	v.(*atomic.Int64).Add(n)
}

// Get is the counter of label.
func (c *CounterVec) Get(label string) int64 {
	if v, ok := c.m.Load(label); ok {
		return v.(*atomic.Int64).Load()
	}
	return 0
}

// Range calls fn with every label and its counter.
func (c *CounterVec) Range(fn func(label string, n int64)) {
	c.m.Range(func(k, v any) bool {
		fn(k.(string), v.(*atomic.Int64).Load())
		return true
	})
}

// ReconcileViolations is dticket_reconcile_violations_total{check}: rows returned by an invariant check (daily
// reconciliation and the hourly inventory check). Should stay 0.
var ReconcileViolations CounterVec

// stuckInvariants (args: $1 = the entry's after, in seconds; R2's $2 = notPaidPendingKeys):
//   - R1, refunds the worker should have finished (02 §6.2–§6.3): APPROVED / PROCESSING / FAILED with no
//     change for 24 h (the job is out of attempts, lost, or the gateway never answers);
//   - R2, attempts older than 72 h (past the D-1 / D-2 sweep: nothing will ask the gateway about them again)
//     that are still CREATED / PENDING, or EXPIRED with no final gateway result recorded — unless the
//     gateway's last answer, obtained after the attempt's own expiry, was a pending code meaning nothing was
//     paid (notPaidPending: VNPay 91 / 01, MoMo 1000 / 42). An EXPIRED attempt with no answer after its
//     expiry (every query failed), or whose gateway still reports money debited or in flight (VNPay 07,
//     MoMo 7000 / 7002 / 9000, any unknown code), is reported.
var stuckInvariants = []struct {
	name, sql string
	args      []any
}{
	{"R1 refund stuck > 24h", `SELECT id::text FROM refund
      WHERE status IN ('APPROVED','PROCESSING','FAILED') AND updated_at < now() - make_interval(secs => $1)`,
		[]any{refundStuckAfter.Seconds()}},
	{"R2 attempt not final > 72h", `SELECT id::text FROM payment_attempt
      WHERE created_at < now() - make_interval(secs => $1) AND (status IN ('CREATED','PENDING')
        OR (status = 'EXPIRED' AND result_source IS NULL
          AND NOT coalesce(last_queried_at > expires_at AND provider::text || ':' || pending_code = ANY($2::text[]), false)))`,
		[]any{attemptStuckAfter.Seconds(), notPaidPendingKeys()}},
}

// awaitingResultSQL is Attempt.awaitsResult in SQL (index pa_awaiting_result, 00009): what QUERY_SWEEP asks
// the gateway about.
const awaitingResultSQL = `(status IN ('CREATED','PENDING') OR (status = 'EXPIRED' AND result_source IS NULL))`

// ReconcileReport is what one reconciliation run did.
type ReconcileReport struct {
	BusinessDate string                // D-1, yyyy-mm-dd
	Swept        int                   // attempts queried
	Changed      int                   // attempts whose result changed something (not Duplicate)
	Errors       int                   // attempts whose query / apply failed (logged)
	Violations   []inventory.Violation // I1–I4, I6, M1–M3, R1, R2
}

// RegisterReconcile adds the daily reconciliation and the hourly inventory invariant check to a runner.
func (s *Service) RegisterReconcile(r *jobs.Runner) {
	r.EveryMax(ReconcileJob, time.Hour, reconcileMaxRun, func(ctx context.Context) error {
		_, _, err := s.ReconcileTick(ctx, time.Now())
		return err
	})
	r.Every(InvariantsJob, time.Hour, func(ctx context.Context) error {
		_, err := s.CheckInventory(ctx)
		return err
	})
}

// ReconcileTick runs the daily reconciliation if now is in [03:00, 09:00) in Vietnam and today's marker is
// absent; ran reports whether it did.
func (s *Service) ReconcileTick(ctx context.Context, now time.Time) (bool, ReconcileReport, error) {
	local := now.In(VN)
	if local.Hour() < reconcileHour || local.Hour() >= reconcileUntilHour {
		return false, ReconcileReport{}, nil
	}
	marker := "reconcile:" + local.Format(time.DateOnly)
	var done bool
	if err := s.pool.QueryRow(ctx, `SELECT EXISTS (SELECT 1 FROM job WHERE dedupe_key = $1)`, marker).Scan(&done); err != nil {
		return false, ReconcileReport{}, err
	}
	if done {
		return false, ReconcileReport{}, nil
	}
	rep, err := s.Reconcile(ctx, local)
	if err != nil {
		return false, rep, err
	}
	_, err = s.pool.Exec(ctx, `INSERT INTO job (queue, dedupe_key, payload, run_at, done_at) VALUES ($1, $2, $3, now(), now())
      ON CONFLICT (dedupe_key) DO NOTHING`, ReconcileJob, marker, map[string]any{"businessDate": rep.BusinessDate,
		"swept": rep.Swept, "changed": rep.Changed, "errors": rep.Errors, "violations": len(rep.Violations)})
	return true, rep, err
}

// Reconcile runs the reconciliation of the business day before today (in Vietnam): QUERY_SWEEP of D-1 and
// D-2, then the invariants. Gateway errors are logged and counted, not returned; a database error is.
func (s *Service) Reconcile(ctx context.Context, today time.Time) (ReconcileReport, error) {
	t := today.In(VN)
	midnight := time.Date(t.Year(), t.Month(), t.Day(), 0, 0, 0, 0, VN)
	from, to := midnight.AddDate(0, 0, -2), midnight
	rep := ReconcileReport{BusinessDate: midnight.AddDate(0, 0, -1).Format(time.DateOnly)}

	rows, err := s.pool.Query(ctx, `SELECT id::text FROM payment_attempt
      WHERE created_at >= $1 AND created_at < $2 AND `+awaitingResultSQL+` ORDER BY created_at, id`, from, to)
	if err != nil {
		return rep, err
	}
	ids, err := pgx.CollectRows(rows, pgx.RowTo[string])
	if err != nil {
		return rep, err
	}
	for _, id := range ids {
		if ctx.Err() != nil {
			return rep, ctx.Err()
		}
		rep.Swept++
		changed, err := s.reconcileAttempt(ctx, id)
		if err != nil {
			rep.Errors++
			s.log.Warn("reconcile: attempt not reconciled", "attemptId", id, "err", err.Error())
			continue
		}
		if changed {
			rep.Changed++
		}
	}

	if rep.Violations, err = s.checkAll(ctx, true); err != nil {
		return rep, err
	}
	s.log.Info("reconcile: done", "businessDate", rep.BusinessDate, "swept", rep.Swept, "changed", rep.Changed,
		"errors", rep.Errors, "violations", len(rep.Violations))
	return rep, nil
}

// reconcileAttempt queries one attempt (still awaiting a result) and applies the answer as RECONCILIATION.
func (s *Service) reconcileAttempt(ctx context.Context, id string) (bool, error) {
	a, err := loadAttempt(ctx, s.pool, id)
	if err != nil {
		return false, err
	}
	if !a.awaitsResult() {
		return false, nil
	}
	out, _, err := s.queryAs(ctx, a, SourceReconciliation)
	if err != nil {
		return false, err
	}
	if _, err := s.pool.Exec(ctx, `UPDATE payment_attempt SET query_count = query_count + 1, last_queried_at = now(),
        updated_at = now() WHERE id = $1`, a.ID); err != nil {
		return false, err
	}
	return out != Duplicate && out != NotFound, nil
}

// CheckInventory is the hourly inventory.invariants task: I1–I4, I6 on one snapshot, reported like the
// daily run.
func (s *Service) CheckInventory(ctx context.Context) ([]inventory.Violation, error) {
	return s.checkAll(ctx, false)
}

// checkAll runs the inventory invariants (and with money, M1–M3, R1 and R2) in one REPEATABLE READ read-only
// tx, then logs and counts every violation.
func (s *Service) checkAll(ctx context.Context, money bool) ([]inventory.Violation, error) {
	var out []inventory.Violation
	err := pgx.BeginTxFunc(ctx, s.pool, pgx.TxOptions{IsoLevel: pgx.RepeatableRead, AccessMode: pgx.ReadOnly},
		func(tx pgx.Tx) error {
			v, err := inventory.CheckInvariants(ctx, tx)
			if err != nil {
				return err
			}
			out = append(out, v...)
			if !money {
				return nil
			}
			if v, err = CheckMoneyInvariants(ctx, tx); err != nil {
				return err
			}
			out = append(out, v...)
			for _, inv := range stuckInvariants {
				rows, err := tx.Query(ctx, inv.sql, inv.args...)
				if err != nil {
					return fmt.Errorf("invariant %s: %w", inv.name, err)
				}
				refs, err := pgx.CollectRows(rows, pgx.RowTo[string])
				if err != nil {
					return fmt.Errorf("invariant %s: %w", inv.name, err)
				}
				for _, r := range refs {
					out = append(out, inventory.Violation{Invariant: inv.name, Ref: r})
				}
			}
			return nil
		})
	if err != nil {
		return nil, err
	}
	s.reportViolations(out)
	return out, nil
}

// reportViolations logs each violation at ERROR (alert=P1; the key "level" is slog's own) and counts it.
func (s *Service) reportViolations(vs []inventory.Violation) {
	per := map[string]int{}
	for _, v := range vs {
		per[v.Invariant]++
		ReconcileViolations.Add(v.Invariant, 1)
		if per[v.Invariant] <= maxLoggedPerCheck {
			s.log.Error("reconcile: invariant violated", "alert", "P1", "check", v.Invariant, "ref", v.Ref)
		}
	}
	for check, n := range per {
		if n > maxLoggedPerCheck {
			s.log.Error("reconcile: invariant violated (more rows)", "alert", "P1", "check", check, "rows", n)
		}
	}
}
