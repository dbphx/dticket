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

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
)

// Handler processes one job payload. It must be idempotent: delivery is at least once.
type Handler func(ctx context.Context, payload json.RawMessage) error

// ErrRetryAt asks the runner to re-run the job at At without counting a failure.
type ErrRetryAt struct{ At time.Time }

func (e ErrRetryAt) Error() string { return "retry at " + e.At.Format(time.RFC3339) }

// Enqueue inserts a job in the caller's business tx. A repeated dedupeKey is a no-op.
func Enqueue(ctx context.Context, tx pgx.Tx, queue, dedupeKey string, payload any, runAt time.Time) error {
	b, err := json.Marshal(payload)
	if err != nil {
		return fmt.Errorf("job marshal: %w", err)
	}
	var key *string
	if dedupeKey != "" {
		key = &dedupeKey
	}
	_, err = tx.Exec(ctx, `INSERT INTO job (queue, dedupe_key, payload, run_at) VALUES ($1,$2,$3,$4)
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
	if batch < 1 {
		batch = 1
	}
	r.queues = append(r.queues, queueCfg{queue, h, lease, batch})
}

func (r *Runner) Every(name string, period time.Duration, fn func(ctx context.Context) error) {
	r.every = append(r.every, everyCfg{name, period, fn})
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
		for _, j := range jobs {
			r.process(ctx, q, j)
		}
		if len(jobs) < q.batch {
			return
		}
	}
}

func (r *Runner) claim(ctx context.Context, q queueCfg) ([]claimed, error) {
	rows, err := r.pool.Query(ctx, `
WITH due AS (
  SELECT id FROM job
   WHERE queue=$1 AND done_at IS NULL AND run_at <= now() AND (locked_until IS NULL OR locked_until < now())
   ORDER BY run_at LIMIT $2 FOR UPDATE SKIP LOCKED)
UPDATE job j SET locked_until = now() + $3::interval, attempts = j.attempts + 1
  FROM due WHERE j.id = due.id
RETURNING j.id, j.payload, j.attempts, j.max_attempts`, q.name, q.batch, fmt.Sprintf("%d microseconds", q.lease.Microseconds()))
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []claimed
	for rows.Next() {
		var c claimed
		if err := rows.Scan(&c.id, &c.payload, &c.attempts, &c.maxAttempts); err != nil {
			return nil, err
		}
		out = append(out, c)
	}
	return out, rows.Err()
}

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
	err := r.safeCall(ctx, q.h, j.payload)
	// Finish writes survive shutdown so an in-flight job is never left half-recorded.
	wctx := context.WithoutCancel(ctx)
	var uerr error
	var retry ErrRetryAt
	switch {
	case err == nil:
		_, uerr = r.pool.Exec(wctx, `UPDATE job SET done_at=now(), locked_until=NULL WHERE id=$1`, j.id)
	case errors.As(err, &retry):
		_, uerr = r.pool.Exec(wctx, `UPDATE job SET run_at=$2, attempts=attempts-1, locked_until=NULL WHERE id=$1`, j.id, retry.At)
	case ctx.Err() != nil:
		// Interrupted by shutdown: leave it to the lease to expire, then it is retried.
		r.log.Warn("job interrupted by shutdown", "queue", q.name, "id", j.id, "err", err)
	case j.attempts >= j.maxAttempts:
		r.log.Error("job failed permanently", "queue", q.name, "id", j.id, "attempts", j.attempts, "err", err)
		_, uerr = r.pool.Exec(wctx, `UPDATE job SET done_at=now(), locked_until=NULL, last_error=$2 WHERE id=$1`, j.id, err.Error())
	default:
		r.log.Warn("job failed, will retry", "queue", q.name, "id", j.id, "attempts", j.attempts, "err", err)
		_, uerr = r.pool.Exec(wctx, `UPDATE job SET run_at=now()+$3::interval, locked_until=NULL, last_error=$2 WHERE id=$1`,
			j.id, err.Error(), fmt.Sprintf("%d microseconds", backoff(j.attempts).Microseconds()))
	}
	if uerr != nil {
		r.log.Error("job finish update", "queue", q.name, "id", j.id, "err", uerr)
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

// runEvery runs fn under a session advisory lock on a dedicated connection, released after the run.
func (r *Runner) runEvery(ctx context.Context, e everyCfg) {
	conn, err := r.pool.Acquire(ctx)
	if err != nil {
		if ctx.Err() == nil {
			r.log.Error("every acquire", "name", e.name, "err", err)
		}
		return
	}
	defer conn.Release()
	var got bool
	if err := conn.QueryRow(ctx, `SELECT pg_try_advisory_lock(hashtext($1))`, e.name).Scan(&got); err != nil {
		if ctx.Err() == nil {
			r.log.Error("every lock", "name", e.name, "err", err)
		}
		return
	}
	if !got {
		return
	}
	defer func() {
		uctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 5*time.Second)
		defer cancel()
		var ok bool
		if err := conn.QueryRow(uctx, `SELECT pg_advisory_unlock(hashtext($1))`, e.name).Scan(&ok); err != nil || !ok {
			// A connection that may still hold the lock must not return to the pool.
			r.log.Error("every unlock", "name", e.name, "ok", ok, "err", err)
			_ = conn.Conn().Close(uctx)
		}
	}()
	if err := r.safeEvery(ctx, e.fn); err != nil && ctx.Err() == nil {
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
