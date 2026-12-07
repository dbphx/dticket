//go:build int

package jobs

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/stretchr/testify/require"

	"github.com/dticket/backend/internal/testkit"
)

func setup(t *testing.T) (context.Context, *pgxpool.Pool) {
	ctx := context.Background()
	pool, err := pgxpool.New(ctx, testkit.StartPG(t))
	require.NoError(t, err)
	t.Cleanup(pool.Close)
	return ctx, pool
}

func enqueue(t *testing.T, ctx context.Context, pool *pgxpool.Pool, queue, key string, payload any, at time.Time) {
	t.Helper()
	tx, err := pool.Begin(ctx)
	require.NoError(t, err)
	require.NoError(t, Enqueue(ctx, tx, queue, key, payload, at))
	require.NoError(t, tx.Commit(ctx))
}

func newRunner(pool *pgxpool.Pool) *Runner {
	r := NewRunner(pool, slog.New(slog.NewTextHandler(io.Discard, nil)))
	r.PollInterval = 50 * time.Millisecond
	return r
}

func start(ctx context.Context, rs ...*Runner) (stop func()) {
	cctx, cancel := context.WithCancel(ctx)
	var wg sync.WaitGroup
	for _, r := range rs {
		wg.Add(1)
		go func() { defer wg.Done(); _ = r.Run(cctx) }()
	}
	return func() { cancel(); wg.Wait() }
}

func TestEnqueueDedupe(t *testing.T) {
	ctx, pool := setup(t)
	enqueue(t, ctx, pool, "q", "k1", map[string]int{"a": 1}, time.Now())
	enqueue(t, ctx, pool, "q", "k1", map[string]int{"a": 2}, time.Now())
	var n int
	require.NoError(t, pool.QueryRow(ctx, `SELECT count(*) FROM job`).Scan(&n))
	require.Equal(t, 1, n)
}

func TestEnqueueRollback(t *testing.T) {
	ctx, pool := setup(t)
	tx, err := pool.Begin(ctx)
	require.NoError(t, err)
	require.NoError(t, Enqueue(ctx, tx, "q", "k1", 1, time.Now()))
	require.NoError(t, tx.Rollback(ctx))
	var n int
	require.NoError(t, pool.QueryRow(ctx, `SELECT count(*) FROM job`).Scan(&n))
	require.Equal(t, 0, n)
}

func TestRunnerSkipLocked(t *testing.T) {
	ctx, pool := setup(t)
	for i := 0; i < 200; i++ {
		enqueue(t, ctx, pool, "q", fmt.Sprintf("k%d", i), map[string]int{"i": i}, time.Now())
	}
	var seen sync.Map
	var dup, total atomic.Int32
	h := func(_ context.Context, p json.RawMessage) error {
		var v struct{ I int }
		_ = json.Unmarshal(p, &v)
		if _, loaded := seen.LoadOrStore(v.I, true); loaded {
			dup.Add(1)
		}
		time.Sleep(5 * time.Millisecond)
		total.Add(1)
		return nil
	}
	r1, r2 := newRunner(pool), newRunner(pool)
	r1.Handle("q", h, time.Minute, 10)
	r2.Handle("q", h, time.Minute, 10)
	stop := start(ctx, r1, r2)
	require.Eventually(t, func() bool { return total.Load() >= 200 }, 20*time.Second, 50*time.Millisecond)
	stop()
	require.Equal(t, int32(0), dup.Load())
	require.Equal(t, int32(200), total.Load())
	var open int
	require.NoError(t, pool.QueryRow(ctx, `SELECT count(*) FROM job WHERE done_at IS NULL`).Scan(&open))
	require.Equal(t, 0, open)
}

func TestRunnerBackoff(t *testing.T) {
	ctx, pool := setup(t)
	enqueue(t, ctx, pool, "q", "k", 1, time.Now())
	r := newRunner(pool)
	var calls atomic.Int32
	r.Handle("q", func(context.Context, json.RawMessage) error { calls.Add(1); return errors.New("boom") }, time.Minute, 1)
	stop := start(ctx, r)
	require.Eventually(t, func() bool { return calls.Load() >= 1 }, 5*time.Second, 20*time.Millisecond)
	time.Sleep(300 * time.Millisecond)
	stop()
	var attempts int
	var future bool
	var lastErr *string
	var done bool
	require.NoError(t, pool.QueryRow(ctx, `SELECT attempts, run_at > now(), last_error, done_at IS NOT NULL FROM job`).
		Scan(&attempts, &future, &lastErr, &done))
	require.Equal(t, 1, attempts)
	require.True(t, future)
	require.NotNil(t, lastErr)
	require.Contains(t, *lastErr, "boom")
	require.False(t, done)
	require.Equal(t, int32(1), calls.Load(), "not rerun before backoff")
}

func TestRunnerMaxAttempts(t *testing.T) {
	ctx, pool := setup(t)
	enqueue(t, ctx, pool, "q", "k", 1, time.Now())
	_, err := pool.Exec(ctx, `UPDATE job SET max_attempts=1`)
	require.NoError(t, err)
	r := newRunner(pool)
	r.Handle("q", func(context.Context, json.RawMessage) error { return errors.New("fatal") }, time.Minute, 1)
	stop := start(ctx, r)
	require.Eventually(t, func() bool {
		var d bool
		_ = pool.QueryRow(ctx, `SELECT done_at IS NOT NULL FROM job`).Scan(&d)
		return d
	}, 5*time.Second, 50*time.Millisecond)
	stop()
	var le string
	var at int
	require.NoError(t, pool.QueryRow(ctx, `SELECT last_error, attempts FROM job`).Scan(&le, &at))
	require.Contains(t, le, "fatal")
	require.Equal(t, 1, at)
}

func TestRunnerRetryAt(t *testing.T) {
	ctx, pool := setup(t)
	enqueue(t, ctx, pool, "q", "k", 1, time.Now())
	at := time.Now().Add(time.Hour).Truncate(time.Second)
	r := newRunner(pool)
	var calls atomic.Int32
	r.Handle("q", func(context.Context, json.RawMessage) error { calls.Add(1); return ErrRetryAt{At: at} }, time.Minute, 1)
	stop := start(ctx, r)
	require.Eventually(t, func() bool { return calls.Load() >= 1 }, 5*time.Second, 20*time.Millisecond)
	time.Sleep(300 * time.Millisecond)
	stop()
	var attempts int
	var runAt time.Time
	var done bool
	require.NoError(t, pool.QueryRow(ctx, `SELECT attempts, run_at, done_at IS NOT NULL FROM job`).Scan(&attempts, &runAt, &done))
	require.Equal(t, 0, attempts, "retry-at does not count as a failure")
	require.WithinDuration(t, at, runAt, time.Second)
	require.False(t, done)
}

// Two runners, one task name: the lease row keeps runs from overlapping.
func TestEveryNoOverlap(t *testing.T) {
	ctx, pool := setup(t)
	var cur, max, runs atomic.Int32
	fn := func(context.Context) error {
		n := cur.Add(1)
		for {
			m := max.Load()
			if n <= m || max.CompareAndSwap(m, n) {
				break
			}
		}
		time.Sleep(150 * time.Millisecond)
		cur.Add(-1)
		runs.Add(1)
		return nil
	}
	r1, r2 := newRunner(pool), newRunner(pool)
	r1.Every("tick", 20*time.Millisecond, fn)
	r2.Every("tick", 20*time.Millisecond, fn)
	stop := start(ctx, r1, r2)
	require.Eventually(t, func() bool { return runs.Load() >= 5 }, 10*time.Second, 50*time.Millisecond)
	stop()
	require.Equal(t, int32(1), max.Load())
}

// Periodic tasks pin no connection while they run (lease row, not a session lock): many tasks whose fn
// uses the pool all run on a 2-connection pool.
func TestEveryManyTasksSmallPool(t *testing.T) {
	ctx, big := setup(t)
	pool := smallPool(t, ctx, big, 2)
	r := newRunner(pool)
	var runs [6]atomic.Int32
	for i := range runs {
		r.Every(fmt.Sprintf("task-%d", i), 50*time.Millisecond, func(ctx context.Context) error {
			var one int
			if err := pool.QueryRow(ctx, `SELECT 1 FROM pg_sleep(0.05)`).Scan(&one); err != nil {
				return err
			}
			runs[i].Add(1)
			return nil
		})
	}
	stop := start(ctx, r)
	defer stop()
	require.Eventually(t, func() bool {
		for i := range runs {
			if runs[i].Load() < 2 {
				return false
			}
		}
		return true
	}, 10*time.Second, 50*time.Millisecond)
}

// A long periodic task (a slow reconciliation) does not hold back a short one (the hold sweeper), even on
// the smallest pool.
func TestEveryLongTaskDoesNotDelayShort(t *testing.T) {
	ctx, big := setup(t)
	pool := smallPool(t, ctx, big, 2)
	r := newRunner(pool)
	longStarted := make(chan struct{})
	var once sync.Once
	r.Every("long", time.Hour, func(ctx context.Context) error {
		once.Do(func() { close(longStarted) })
		select { // a gateway outage: minutes, without a connection
		case <-ctx.Done():
		case <-time.After(5 * time.Second):
		}
		return nil
	})
	var short atomic.Int32
	r.Every("short", 50*time.Millisecond, func(ctx context.Context) error {
		_, err := pool.Exec(ctx, `SELECT 1`)
		if err == nil {
			short.Add(1)
		}
		return err
	})
	stop := start(ctx, r)
	defer stop()
	<-longStarted
	from := short.Load()
	require.Eventually(t, func() bool { return short.Load() >= from+10 }, 3*time.Second, 20*time.Millisecond)
}

// A holder that crashed mid-run (its lease row still taken) blocks the task until the lease runs out; then
// another runner takes over.
func TestEveryLeaseExpiryTakeover(t *testing.T) {
	ctx, pool := setup(t)
	_, err := pool.Exec(ctx, `INSERT INTO periodic_lease (name, holder, until) VALUES ('crashy', 'dead-instance', now() + interval '1500 milliseconds')`)
	require.NoError(t, err)
	r := newRunner(pool)
	var firstRun atomic.Int64
	began := time.Now()
	r.Every("crashy", 50*time.Millisecond, func(context.Context) error {
		firstRun.CompareAndSwap(0, int64(time.Since(began)))
		return nil
	})
	stop := start(ctx, r)
	defer stop()
	require.Eventually(t, func() bool { return firstRun.Load() > 0 }, 5*time.Second, 20*time.Millisecond)
	require.GreaterOrEqual(t, time.Duration(firstRun.Load()), time.Second, "ran while the crashed holder's lease was live")
	// the run gives its lease back (until = now): the row is free and names this run's holder
	require.Eventually(t, func() bool {
		var free bool
		var holder string
		return pool.QueryRow(ctx, `SELECT until <= now(), holder FROM periodic_lease WHERE name = 'crashy'`).Scan(&free, &holder) == nil &&
			free && holder != "dead-instance"
	}, 2*time.Second, 20*time.Millisecond)
}

// A run outliving its lease (maxRun) has its ctx cancelled, so a takeover never overlaps it.
func TestEveryMaxRunCancels(t *testing.T) {
	ctx, pool := setup(t)
	r := newRunner(pool)
	cancelled := make(chan struct{})
	var once sync.Once
	r.EveryMax("bounded", time.Hour, 300*time.Millisecond, func(ctx context.Context) error {
		<-ctx.Done()
		once.Do(func() { close(cancelled) })
		return ctx.Err()
	})
	stop := start(ctx, r)
	defer stop()
	select {
	case <-cancelled:
	case <-time.After(3 * time.Second):
		t.Fatal("fn was not cancelled at the end of its lease")
	}
}

func smallPool(t *testing.T, ctx context.Context, big *pgxpool.Pool, n int32) *pgxpool.Pool {
	t.Helper()
	cfg := big.Config().Copy()
	cfg.MaxConns = n
	pool, err := pgxpool.NewWithConfig(ctx, cfg)
	require.NoError(t, err)
	t.Cleanup(pool.Close)
	return pool
}

func TestRunStopsAfterInflight(t *testing.T) {
	ctx, pool := setup(t)
	enqueue(t, ctx, pool, "q", "k", 1, time.Now())
	r := newRunner(pool)
	started := make(chan struct{})
	var finished atomic.Bool
	r.Handle("q", func(context.Context, json.RawMessage) error {
		close(started)
		time.Sleep(300 * time.Millisecond)
		finished.Store(true)
		return nil
	}, time.Minute, 1)
	stop := start(ctx, r)
	<-started
	stop()
	require.True(t, finished.Load())
	var done bool
	require.NoError(t, pool.QueryRow(ctx, `SELECT done_at IS NOT NULL FROM job`).Scan(&done))
	require.True(t, done)
}

func TestCleanup(t *testing.T) {
	ctx, pool := setup(t)
	enqueue(t, ctx, pool, "q", "old", 1, time.Now())
	enqueue(t, ctx, pool, "q", "new", 1, time.Now())
	_, err := pool.Exec(ctx, `UPDATE job SET done_at = now() - interval '8 days' WHERE dedupe_key='old'`)
	require.NoError(t, err)
	_, err = pool.Exec(ctx, `UPDATE job SET done_at = now() WHERE dedupe_key='new'`)
	require.NoError(t, err)
	require.NoError(t, newRunner(pool).cleanup(ctx))
	var n int
	require.NoError(t, pool.QueryRow(ctx, `SELECT count(*) FROM job`).Scan(&n))
	require.Equal(t, 1, n)
}

func TestBatchConcurrentLease(t *testing.T) {
	ctx, pool := setup(t)
	for i := 0; i < 8; i++ {
		enqueue(t, ctx, pool, "q", fmt.Sprintf("k%d", i), map[string]int{"i": i}, time.Now())
	}
	var counts sync.Map
	var total atomic.Int32
	h := func(_ context.Context, p json.RawMessage) error {
		var v struct{ I int }
		_ = json.Unmarshal(p, &v)
		c, _ := counts.LoadOrStore(v.I, new(atomic.Int32))
		c.(*atomic.Int32).Add(1)
		time.Sleep(300 * time.Millisecond)
		total.Add(1)
		return nil
	}
	// the lease (5 s) is far above the handler's 300 ms: a slow CI scheduler must not let a lease lapse mid-run
	// (that is TestLeaseExpiryReclaim's subject, not this test's: here every job runs exactly once)
	r1, r2 := newRunner(pool), newRunner(pool)
	r1.Handle("q", h, 5*time.Second, 4)
	r2.Handle("q", h, 5*time.Second, 4)
	stop := start(ctx, r1, r2)
	require.Eventually(t, func() bool { return total.Load() >= 8 }, 20*time.Second, 50*time.Millisecond)
	time.Sleep(800 * time.Millisecond)
	stop()
	for i := 0; i < 8; i++ {
		c, ok := counts.Load(i)
		require.True(t, ok)
		require.Equal(t, int32(1), c.(*atomic.Int32).Load(), "job %d", i)
	}
}

func TestLeaseExpiryReclaim(t *testing.T) {
	ctx, pool := setup(t)
	enqueue(t, ctx, pool, "q", "k", 1, time.Now())
	q := queueCfg{name: "q", lease: time.Minute, batch: 1}
	crashed := newRunner(pool)
	cl, err := crashed.claim(ctx, q) // claimed and never finished: simulated crash
	require.NoError(t, err)
	require.Len(t, cl, 1)

	r := newRunner(pool)
	var calls atomic.Int32
	r.Handle("q", func(context.Context, json.RawMessage) error { calls.Add(1); return nil }, time.Minute, 1)
	stop := start(ctx, r)
	defer stop()
	time.Sleep(300 * time.Millisecond) // several polls while the lease (1 min) is live
	require.Equal(t, int32(0), calls.Load(), "still leased")
	// the lease runs out (driven by SQL, not by the wall clock): the job is reclaimed and runs once
	_, err = pool.Exec(ctx, `UPDATE job SET locked_until = now() - interval '1 second' WHERE dedupe_key = 'k'`)
	require.NoError(t, err)
	require.Eventually(t, func() bool { return calls.Load() == 1 }, 5*time.Second, 50*time.Millisecond)
}

func TestFinishFencing(t *testing.T) {
	ctx, pool := setup(t)
	enqueue(t, ctx, pool, "q", "k", 1, time.Now())
	q := queueCfg{name: "q", lease: time.Minute, batch: 1, h: func(context.Context, json.RawMessage) error { return nil }}
	r1, r2 := newRunner(pool), newRunner(pool)
	c1, err := r1.claim(ctx, q)
	require.NoError(t, err)
	require.Len(t, c1, 1)
	_, err = pool.Exec(ctx, `UPDATE job SET locked_until = now() - interval '1 second'`) // r1's lease ran out
	require.NoError(t, err)
	c2, err := r2.claim(ctx, q)
	require.NoError(t, err)
	require.Len(t, c2, 1)

	r1.process(ctx, q, c1[0]) // stale owner finishes: ignored
	var done bool
	var attempts int
	require.NoError(t, pool.QueryRow(ctx, `SELECT done_at IS NOT NULL, attempts FROM job`).Scan(&done, &attempts))
	require.False(t, done)
	require.Equal(t, 2, attempts)
	r2.process(ctx, q, c2[0])
	require.NoError(t, pool.QueryRow(ctx, `SELECT done_at IS NOT NULL FROM job`).Scan(&done))
	require.True(t, done)
}

func TestCrashedJobDeadLettered(t *testing.T) {
	ctx, pool := setup(t)
	enqueue(t, ctx, pool, "q", "k", 1, time.Now())
	_, err := pool.Exec(ctx, `UPDATE job SET attempts=max_attempts, locked_until=now()-interval '10 seconds', last_error='boom'`)
	require.NoError(t, err)
	r := newRunner(pool)
	var calls atomic.Int32
	r.Handle("q", func(context.Context, json.RawMessage) error { calls.Add(1); return nil }, time.Minute, 1)
	stop := start(ctx, r)
	time.Sleep(500 * time.Millisecond)
	stop()
	require.Equal(t, int32(0), calls.Load())
	var le string
	var done bool
	require.NoError(t, pool.QueryRow(ctx, `SELECT last_error, done_at IS NOT NULL FROM job`).Scan(&le, &done))
	require.True(t, done)
	require.Contains(t, le, "boom; max attempts exceeded (crashed)")
}

func TestHandlerPanicRecovered(t *testing.T) {
	ctx, pool := setup(t)
	enqueue(t, ctx, pool, "q", "k", 1, time.Now())
	r := newRunner(pool)
	var calls atomic.Int32
	r.Handle("q", func(context.Context, json.RawMessage) error { calls.Add(1); panic("kaboom") }, time.Minute, 1)
	stop := start(ctx, r)
	require.Eventually(t, func() bool { return calls.Load() >= 1 }, 5*time.Second, 20*time.Millisecond)
	time.Sleep(300 * time.Millisecond)
	stop()
	var le string
	var attempts int
	require.NoError(t, pool.QueryRow(ctx, `SELECT last_error, attempts FROM job`).Scan(&le, &attempts))
	require.Contains(t, le, "kaboom")
	require.Equal(t, 1, attempts)
}

func TestErrRetryAtPointer(t *testing.T) {
	ctx, pool := setup(t)
	enqueue(t, ctx, pool, "q", "k", 1, time.Now())
	at := time.Now().Add(time.Hour).Truncate(time.Second)
	r := newRunner(pool)
	var calls atomic.Int32
	r.Handle("q", func(context.Context, json.RawMessage) error {
		calls.Add(1)
		return fmt.Errorf("wrap: %w", &ErrRetryAt{At: at})
	}, time.Minute, 1)
	stop := start(ctx, r)
	require.Eventually(t, func() bool { return calls.Load() >= 1 }, 5*time.Second, 20*time.Millisecond)
	time.Sleep(300 * time.Millisecond)
	stop()
	var attempts int
	require.NoError(t, pool.QueryRow(ctx, `SELECT attempts FROM job`).Scan(&attempts))
	require.Equal(t, 0, attempts)
}

// A stale owner must not finish a job whose newer owner rescheduled it with ErrRetryAt: ErrRetryAt gives the
// attempt back (attempts-1), so the retry counter is no fence. A claims (attempts 1), its lease runs out, B
// claims (attempts 2) and reschedules (attempts back to 1), then A finishes: A's write must match nothing.
func TestFinishFencingAfterRetryAt(t *testing.T) {
	ctx, pool := setup(t)
	enqueue(t, ctx, pool, "q", "k", 1, time.Now())
	at := time.Now().Add(time.Hour).Truncate(time.Second)
	qa := queueCfg{name: "q", lease: time.Minute, batch: 1, h: func(context.Context, json.RawMessage) error { return nil }}
	qb := queueCfg{name: "q", lease: time.Minute, batch: 1, h: func(context.Context, json.RawMessage) error { return ErrRetryAt{At: at} }}
	var logs syncBuf
	a := NewRunner(pool, slog.New(slog.NewTextHandler(&logs, nil)))
	b := newRunner(pool)
	ca, err := a.claim(ctx, qa)
	require.NoError(t, err)
	require.Len(t, ca, 1)
	_, err = pool.Exec(ctx, `UPDATE job SET locked_until = now() - interval '1 second'`) // A's lease ran out
	require.NoError(t, err)
	cb, err := b.claim(ctx, qb)
	require.NoError(t, err)
	require.Len(t, cb, 1)

	b.process(ctx, qb, cb[0]) // B reschedules: attempts back to 1
	a.process(ctx, qa, ca[0]) // A, the stale owner, finishes: must be ignored

	var done bool
	var attempts int
	var runAt time.Time
	require.NoError(t, pool.QueryRow(ctx, `SELECT done_at IS NOT NULL, attempts, run_at FROM job`).Scan(&done, &attempts, &runAt))
	require.False(t, done, "the stale owner finished a job its successor rescheduled")
	require.Equal(t, 1, attempts, "ErrRetryAt does not count as a failure")
	require.True(t, runAt.Equal(at), "run_at is B's: %v", runAt)
	require.Contains(t, logs.String(), "lease lost")
}

type syncBuf struct {
	mu sync.Mutex
	b  []byte
}

func (s *syncBuf) Write(p []byte) (int, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.b = append(s.b, p...)
	return len(p), nil
}

func (s *syncBuf) String() string { s.mu.Lock(); defer s.mu.Unlock(); return string(s.b) }
