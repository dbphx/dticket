// Package jobs is the Postgres-backed job queue and periodic-task runner (07 §4.4).
package jobs

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"sync"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jackc/pgx/v5/pgxpool"
)

// Handler processes one job payload. It must be idempotent (delivery is at least once) and safe for
// concurrent invocation: with batch > 1 a queue's handler runs concurrently with itself.
type Handler func(ctx context.Context, payload json.RawMessage) error

// ErrRetryAt asks the runner to re-run the job at At without counting a failure.
type ErrRetryAt struct{ At time.Time }

func (e ErrRetryAt) Error() string { return "retry at " + e.At.Format(time.RFC3339) }

// Enqueue inserts a job in the caller's business tx. A repeated dedupeKey is a no-op.
func Enqueue(ctx context.Context, tx pgx.Tx, queue, dedupeKey string, payload any, runAt time.Time) error {
	return EnqueueIn(ctx, tx, "", queue, dedupeKey, payload, runAt)
}

// EnqueueIn is Enqueue into schema's job table ("" = the job table of the search_path). For a process that
// enqueues into another schema's runner during a split (the monolith's TICKETING_MODE=inprocess).
func EnqueueIn(ctx context.Context, tx pgx.Tx, schema, queue, dedupeKey string, payload any, runAt time.Time) error {
	table := "job"
	if schema != "" {
		table = pgx.Identifier{schema, "job"}.Sanitize()
	}
	b, err := json.Marshal(payload)
	if err != nil {
		return fmt.Errorf("job marshal: %w", err)
	}
	var key *string
	if dedupeKey != "" {
		key = &dedupeKey
	}
	_, err = tx.Exec(ctx, `INSERT INTO `+table+` (queue, dedupe_key, payload, run_at) VALUES ($1,$2,$3,$4)
		ON CONFLICT (dedupe_key) DO NOTHING`, queue, key, string(b), runAt)
	return err
}

type queueCfg struct {
	name  string
	h     Handler
	lease time.Duration
	batch int
}

type everyCfg struct {
	name   string
	period time.Duration
	maxRun time.Duration
	fn     func(ctx context.Context) error
}

// Runner polls registered queues and runs periodic tasks. Register before Run.
type Runner struct {
	pool *pgxpool.Pool
	log  *slog.Logger
	// PollInterval is how often each queue is polled (default 500 ms).
	PollInterval time.Duration

	queues []queueCfg
	every  []everyCfg
}

func NewRunner(pool *pgxpool.Pool, log *slog.Logger) *Runner {
	if log == nil {
		log = slog.Default()
	}
	return &Runner{pool: pool, log: log, PollInterval: 500 * time.Millisecond}
}

func (r *Runner) Handle(queue string, h Handler, lease time.Duration, batch int) {
	if lease <= 0 || batch <= 0 {
		panic(fmt.Sprintf("jobs: Handle(%q): lease and batch must be > 0 (got %v, %d)", queue, lease, batch))
	}
	r.queues = append(r.queues, queueCfg{queue, h, lease, batch})
}

// minMaxRun is the smallest default lease of a periodic task (Every).
const minMaxRun = 2 * time.Minute

// Every runs fn every period, guarded by a lease row (periodic_lease) so runs do not overlap across
// instances. This prevents overlap only: with N instances fn may run up to N times per period, so fn must
// be idempotent. The lease lasts max(period, 2 min); fn's ctx is cancelled when it runs out (EveryMax sets
// another bound). No connection is pinned while fn runs: fn gets the whole pool.
func (r *Runner) Every(name string, period time.Duration, fn func(ctx context.Context) error) {
	r.EveryMax(name, period, max(period, minMaxRun), fn)
}

// EveryMax is Every with the run's maximum duration (the lease): a run still going after maxRun has its
// ctx cancelled, and after a crash another instance may take over once maxRun has passed.
func (r *Runner) EveryMax(name string, period, maxRun time.Duration, fn func(ctx context.Context) error) {
	if period <= 0 || maxRun <= 0 {
		panic(fmt.Sprintf("jobs: Every(%q): period and maxRun must be > 0 (got %v, %v)", name, period, maxRun))
	}
	r.every = append(r.every, everyCfg{name, period, maxRun, fn})
}

// Run blocks until ctx is cancelled and all in-flight handlers have finished.
func (r *Runner) Run(ctx context.Context) error {
	var wg sync.WaitGroup
	loop := func(period time.Duration, f func()) {
		wg.Add(1)
		go func() {
			defer wg.Done()
			t := time.NewTicker(period)
			defer t.Stop()
			for {
				f()
				select {
				case <-ctx.Done():
					return
				case <-t.C:
				}
			}
		}()
	}
	for _, q := range r.queues {
		loop(r.PollInterval, func() { r.drain(ctx, q) })
	}
	for _, e := range r.every {
		loop(e.period, func() { r.runEvery(ctx, e) })
	}
	loop(time.Hour, func() {
		if err := r.cleanup(ctx); err != nil && ctx.Err() == nil {
			r.log.Error("job cleanup", "err", err)
		}
	})
	wg.Wait()
	return nil
}

type claimed struct {
	id          int64
	payload     json.RawMessage
	attempts    int
	maxAttempts int
	// token is this claim's identity (job.claim_token, a fresh uuid per claim): the fence of the finish write.
	token uuid.UUID
}

// drain claims and processes batches until the queue has nothing due.
func (r *Runner) drain(ctx context.Context, q queueCfg) {
	for ctx.Err() == nil {
		jobs, err := r.claim(ctx, q)
		if err != nil {
			if ctx.Err() == nil {
				r.log.Error("job claim", "queue", q.name, "err", err)
			}
			return
		}
		// Run the batch concurrently: the lease was stamped on the whole batch at claim time, so
		// sequential execution could outlive the lease of later jobs. Each handler is bounded by it.
		var bw sync.WaitGroup
		for _, j := range jobs {
			if ctx.Err() != nil {
				break // leave the rest to lease expiry; no attempts burned beyond the claim
			}
			bw.Add(1)
			go func() {
				defer bw.Done()
				r.process(ctx, q, j)
			}()
		}
		bw.Wait()
		if len(jobs) < q.batch {
			return
		}
	}
}

func (r *Runner) claim(ctx context.Context, q queueCfg) ([]claimed, error) {
	// Dead-letter jobs that used all attempts without finishing (the process died mid-handler).
	if _, err := r.pool.Exec(ctx, `UPDATE job SET done_at=now(), locked_until=NULL, last_error=coalesce(last_error || '; ', '') || 'max attempts exceeded (crashed)'
		WHERE queue=$1 AND done_at IS NULL AND attempts >= max_attempts AND (locked_until IS NULL OR locked_until < now() - interval '5 seconds')`, q.name); err != nil {
		return nil, err
	}
	rows, err := r.pool.Query(ctx, `
WITH due AS (
  SELECT id FROM job
   WHERE queue=$1 AND done_at IS NULL AND attempts < max_attempts AND run_at <= now() AND (locked_until IS NULL OR locked_until < now())
   ORDER BY run_at LIMIT $2 FOR UPDATE SKIP LOCKED)
UPDATE job j SET locked_until = now() + $3::interval, attempts = j.attempts + 1, claim_token = gen_random_uuid()
  FROM due WHERE j.id = due.id
RETURNING j.id, j.payload, j.attempts, j.max_attempts, j.claim_token`, q.name, q.batch, fmt.Sprintf("%d microseconds", q.lease.Microseconds()))
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []claimed
	for rows.Next() {
		var c claimed
		if err := rows.Scan(&c.id, &c.payload, &c.attempts, &c.maxAttempts, &c.token); err != nil {
			return nil, err
		}
		out = append(out, c)
	}
	return out, rows.Err()
}

// Backoff is the runner's retry delay after the n-th failed attempt (2 s, 4 s, 8 s, … capped at 10 min), for
// handlers that count their own attempts and reschedule with ErrRetryAt.
func Backoff(attempts int) time.Duration { return backoff(attempts) }

func backoff(attempts int) time.Duration {
	if attempts >= 10 {
		return 10 * time.Minute
	}
	d := time.Duration(1<<attempts) * time.Second
	if d > 10*time.Minute {
		d = 10 * time.Minute
	}
	return d
}

func (r *Runner) process(ctx context.Context, q queueCfg, j claimed) {
	hctx, cancel := context.WithTimeout(ctx, q.lease)
	err := r.safeCall(hctx, q.h, j.payload)
	cancel()
	// Finish writes survive shutdown so an in-flight job is never left half-recorded. They are fenced on the
	// claim's token: a runner whose lease expired and was re-claimed must not overwrite the new owner. Not on
	// attempts: ErrRetryAt gives the attempt back, so a later claim can carry the stale owner's attempts value.
	wctx := context.WithoutCancel(ctx)
	const fence = ` WHERE id=$1 AND claim_token=$2 AND done_at IS NULL`
	var tag pgconn.CommandTag
	var uerr error
	var retry ErrRetryAt
	var retryP *ErrRetryAt
	switch {
	case err == nil:
		tag, uerr = r.pool.Exec(wctx, `UPDATE job SET done_at=now(), locked_until=NULL`+fence, j.id, j.token)
	case errors.As(err, &retry):
		tag, uerr = r.pool.Exec(wctx, `UPDATE job SET run_at=$3, attempts=attempts-1, locked_until=NULL`+fence, j.id, j.token, retry.At)
	case errors.As(err, &retryP) && retryP != nil:
		tag, uerr = r.pool.Exec(wctx, `UPDATE job SET run_at=$3, attempts=attempts-1, locked_until=NULL`+fence, j.id, j.token, retryP.At)
	case ctx.Err() != nil:
		// Interrupted by shutdown: leave it to the lease to expire, then it is retried.
		r.log.Warn("job interrupted by shutdown", "queue", q.name, "id", j.id, "err", err)
		return
	case j.attempts >= j.maxAttempts:
		r.log.Error("job failed permanently", "queue", q.name, "id", j.id, "attempts", j.attempts, "err", err)
		tag, uerr = r.pool.Exec(wctx, `UPDATE job SET done_at=now(), locked_until=NULL, last_error=$3`+fence, j.id, j.token, err.Error())
	default:
		r.log.Warn("job failed, will retry", "queue", q.name, "id", j.id, "attempts", j.attempts, "err", err)
		tag, uerr = r.pool.Exec(wctx, `UPDATE job SET run_at=now()+$4::interval, locked_until=NULL, last_error=$3`+fence,
			j.id, j.token, err.Error(), fmt.Sprintf("%d microseconds", backoff(j.attempts).Microseconds()))
	}
	if uerr != nil {
		r.log.Error("job finish update", "queue", q.name, "id", j.id, "err", uerr)
	} else if tag.RowsAffected() == 0 {
		r.log.Warn("lease lost", "queue", q.name, "id", j.id, "attempts", j.attempts)
	}
}

func (r *Runner) safeCall(ctx context.Context, h Handler, p json.RawMessage) (err error) {
	defer func() {
		if rec := recover(); rec != nil {
			err = fmt.Errorf("handler panic: %v", rec)
		}
	}()
	return h(ctx, p)
}

// runEvery takes the task's lease row for maxRun (a random token per run; a row whose until has passed —
// finished or crashed holder — is taken over), runs fn bounded by the lease, then gives the lease back.
// Acquire and release are single statements: no connection is held while fn runs.
func (r *Runner) runEvery(ctx context.Context, e everyCfg) {
	holder := uuid.NewString()
	var got string
	err := r.pool.QueryRow(ctx, `INSERT INTO periodic_lease (name, holder, until)
      VALUES ($1, $2, now() + $3::interval)
      ON CONFLICT (name) DO UPDATE SET holder = EXCLUDED.holder, until = EXCLUDED.until
        WHERE periodic_lease.until < now()
      RETURNING holder`, e.name, holder, fmt.Sprintf("%d microseconds", e.maxRun.Microseconds())).Scan(&got)
	if errors.Is(err, pgx.ErrNoRows) {
		return // another run holds it
	}
	if err != nil {
		if ctx.Err() == nil {
			r.log.Error("every lease", "name", e.name, "err", err)
		}
		return
	}
	defer func() {
		uctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 5*time.Second)
		defer cancel()
		if _, err := r.pool.Exec(uctx, `UPDATE periodic_lease SET until = now() WHERE name = $1 AND holder = $2`,
			e.name, holder); err != nil {
			r.log.Error("every release", "name", e.name, "err", err) // the lease runs out by itself
		}
	}()
	fctx, cancel := context.WithTimeout(ctx, e.maxRun)
	defer cancel()
	if err := r.safeEvery(fctx, e.fn); err != nil && ctx.Err() == nil {
		r.log.Error("periodic task failed", "name", e.name, "err", err)
	}
}

func (r *Runner) safeEvery(ctx context.Context, fn func(context.Context) error) (err error) {
	defer func() {
		if rec := recover(); rec != nil {
			err = fmt.Errorf("panic: %v", rec)
		}
	}()
	return fn(ctx)
}

func (r *Runner) cleanup(ctx context.Context) error {
	_, err := r.pool.Exec(ctx, `DELETE FROM job WHERE done_at < now() - interval '7 days'`)
	return err
}
