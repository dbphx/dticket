// Package outboxrelay publishes the outbox table to Kafka (plan services-split, "Outbox and relay"). It runs
// in the process that owns the schema; one relay per schema is the leader (lease row outbox.relay in
// periodic_lease) and the others wait. Publishing is never on a request path: outbox.Add only inserts, and
// with Kafka down the rows stay pending (dticket_outbox_pending grows) until it is back.
//
// Ordering. The relay keeps no cursor. Every batch re-reads the unpublished rows in seq order
// (SELECT … WHERE published_at IS NULL ORDER BY seq, partial index outbox_unpublished), produces them in
// that order and marks them published. Hence:
//   - Per key, Kafka order = commit order: every outbox.Add follows the aggregate's row lock in its
//     transaction (TestOutboxAddAfterLock), so two transactions of one key are serialized and the second
//     takes its seq (nextval at insert) after the first committed. A snapshot that sees the later row
//     therefore sees the earlier one, and seq order is commit order within the key. Records of one key
//     go to one partition and the idempotent producer keeps their order.
//   - A late commit is never skipped: a row of another key whose transaction took a lower seq but commits
//     after higher rows were published is still unpublished, so the next batch reads it (published late,
//     out of seq order across keys, which Kafka does not order anyway).
//   - Crash between produce and mark: the batch is produced again (same dt-event-id); consumers dedupe.
//     The mark is WHERE published_at IS NULL, so published_at is set once.
//   - Handover: a relay that lost its lease stops before its next batch; one still producing when another
//     takes over only adds duplicates of rows the new leader also produces in seq order.
package outboxrelay

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"os"
	"sort"
	"strconv"
	"sync"
	"sync/atomic"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/prometheus/client_golang/prometheus"

	"github.com/dticket/backend/internal/platform/kafkax"
	"github.com/dticket/backend/internal/platform/metrics"
)

// Lease and loop timings (plan: lease 10 s, renewed every 3 s; wake on NOTIFY or every 200 ms).
const (
	LeaseName     = "outbox.relay"
	LeaseTTL      = 10 * time.Second
	RenewEvery    = 3 * time.Second
	AcquireEvery  = 1 * time.Second // a follower's attempt period: takeover ≤ LeaseTTL + AcquireEvery after the last renewal
	PollEvery     = 200 * time.Millisecond
	BatchSize     = 500
	metricsEvery  = 5 * time.Second
	leaseSafety   = time.Second // a leader stops this long before its lease would run out (clock drift, slow renewal)
	maxErrBackoff = 10 * time.Second
)

// Options configures New.
type Options struct {
	Pool     *pgxpool.Pool
	Producer *kafkax.Producer
	// Routes maps an outbox type to its topic; "" = drop (marked published, topic NULL). A type that is not
	// in Routes is left pending.
	Routes map[string]string
	// Schema is the PG schema of the outbox (metric label, NOTIFY channel <schema>_outbox).
	Schema string
	// Holder names this relay in the lease row (unique per process; default host-pid-random).
	Holder string
	Log    *slog.Logger
}

// Relay is one schema's outbox publisher.
type Relay struct {
	o       Options
	types   []string
	channel string

	leaderUntil atomic.Int64 // unix nanos; the relay publishes only while now < leaderUntil
	wake        chan struct{}

	// tests
	afterProduce  func() error // non-nil error: abort the batch after produce, before the mark (a crash)
	releaseOnExit bool
	published     atomic.Int64
}

var (
	metricsOnce    sync.Once
	pendingGauge   *prometheus.GaugeVec
	oldestGauge    *prometheus.GaugeVec
	publishedTotal *prometheus.CounterVec
)

func registerMetrics() {
	metricsOnce.Do(func() {
		pendingGauge = prometheus.NewGaugeVec(prometheus.GaugeOpts{Name: "dticket_outbox_pending",
			Help: "Outbox rows not yet published (published_at IS NULL)."}, []string{"schema"})
		oldestGauge = prometheus.NewGaugeVec(prometheus.GaugeOpts{Name: "dticket_outbox_oldest_pending_seconds",
			Help: "Age of the oldest unpublished outbox row (0 when none)."}, []string{"schema"})
		publishedTotal = prometheus.NewCounterVec(prometheus.CounterOpts{Name: "dticket_relay_published_total",
			Help: "Outbox records the relay published, by topic."}, []string{"topic"})
		metrics.Registry().MustRegister(pendingGauge, oldestGauge, publishedTotal)
	})
}

// New returns a relay; Run starts it.
func New(o Options) *Relay {
	registerMetrics()
	if o.Log == nil {
		o.Log = slog.Default()
	}
	if o.Schema == "" {
		o.Schema = "public"
	}
	if o.Holder == "" {
		host, _ := os.Hostname()
		o.Holder = host + "-" + strconv.Itoa(os.Getpid()) + "-" + uuid.NewString()[:8]
	}
	types := make([]string, 0, len(o.Routes))
	for t := range o.Routes {
		types = append(types, t)
	}
	sort.Strings(types)
	return &Relay{o: o, types: types, channel: o.Schema + "_outbox", wake: make(chan struct{}, 1), releaseOnExit: true}
}

// Run publishes until ctx is done, then gives the lease back. It returns nil on ctx cancellation; Kafka and
// PG errors are logged and retried, never returned.
func (r *Relay) Run(ctx context.Context) error {
	var wg sync.WaitGroup
	wg.Add(3)
	go func() { defer wg.Done(); r.leaseLoop(ctx) }()
	go func() { defer wg.Done(); r.listen(ctx) }()
	go func() { defer wg.Done(); r.metricsLoop(ctx) }()
	defer wg.Wait()

	backoff := time.Duration(0)
	for ctx.Err() == nil {
		if !r.isLeader() {
			r.sleep(ctx, AcquireEvery)
			continue
		}
		n, err := r.publishBatch(ctx)
		if err != nil {
			if ctx.Err() != nil {
				break
			}
			backoff = min(max(2*backoff, time.Second), maxErrBackoff)
			r.o.Log.Error("outbox relay: batch failed", "schema", r.o.Schema, "err", err.Error(), "retryIn", backoff.String())
			sleepCtx(ctx, backoff)
			continue
		}
		backoff = 0
		if n == BatchSize {
			continue
		}
		r.sleep(ctx, PollEvery)
	}
	return nil
}

func (r *Relay) isLeader() bool { return time.Now().UnixNano() < r.leaderUntil.Load() }

// sleep waits d, or less when a NOTIFY (or a new leadership) wakes the relay.
func (r *Relay) sleep(ctx context.Context, d time.Duration) {
	t := time.NewTimer(d)
	defer t.Stop()
	select {
	case <-ctx.Done():
	case <-t.C:
	case <-r.wake:
	}
}

func sleepCtx(ctx context.Context, d time.Duration) {
	t := time.NewTimer(d)
	defer t.Stop()
	select {
	case <-ctx.Done():
	case <-t.C:
	}
}

func (r *Relay) poke() {
	select {
	case r.wake <- struct{}{}:
	default:
	}
}

// leaseLoop takes the lease (followers every AcquireEvery) and renews it (every RenewEvery). A lost lease
// clears leadership at once; a renewal that fails on an error lets it run out (leaderUntil).
func (r *Relay) leaseLoop(ctx context.Context) {
	for ctx.Err() == nil {
		was := r.isLeader()
		start := time.Now()
		ok, err := r.takeLease(ctx)
		switch {
		case err != nil:
			if ctx.Err() == nil {
				r.o.Log.Warn("outbox relay: lease", "schema", r.o.Schema, "err", err.Error())
			}
		case ok:
			r.leaderUntil.Store(start.Add(LeaseTTL - leaseSafety).UnixNano())
			if !was {
				r.o.Log.Info("outbox relay: leader", "schema", r.o.Schema, "holder", r.o.Holder)
				r.poke()
			}
		default:
			if was {
				r.o.Log.Warn("outbox relay: lease lost", "schema", r.o.Schema, "holder", r.o.Holder)
			}
			r.leaderUntil.Store(0)
		}
		d := AcquireEvery
		if r.isLeader() {
			d = RenewEvery
		}
		sleepCtx(ctx, d)
	}
	if r.releaseOnExit && r.isLeader() {
		r.leaderUntil.Store(0)
		uctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 2*time.Second)
		defer cancel()
		if _, err := r.o.Pool.Exec(uctx, `UPDATE periodic_lease SET until = now() WHERE name = $1 AND holder = $2`,
			LeaseName, r.o.Holder); err != nil {
			r.o.Log.Warn("outbox relay: lease release", "err", err.Error()) // it runs out by itself
		}
	}
}

// takeLease takes the lease when it is free or expired, or renews it when this relay holds it.
func (r *Relay) takeLease(ctx context.Context) (bool, error) {
	qctx, cancel := context.WithTimeout(ctx, 2*time.Second)
	defer cancel()
	var got string
	err := r.o.Pool.QueryRow(qctx, `INSERT INTO periodic_lease (name, holder, until)
      VALUES ($1, $2, now() + make_interval(secs => $3))
      ON CONFLICT (name) DO UPDATE SET holder = EXCLUDED.holder, until = EXCLUDED.until
        WHERE periodic_lease.until < now() OR periodic_lease.holder = EXCLUDED.holder
      RETURNING holder`, LeaseName, r.o.Holder, LeaseTTL.Seconds()).Scan(&got)
	if errors.Is(err, pgx.ErrNoRows) {
		return false, nil
	}
	return err == nil, err
}

// listen wakes the relay on NOTIFY <schema>_outbox (sent at the commit of every outbox insert) over its
// own connection (not one of the pool's). Without it the relay still polls every PollEvery.
func (r *Relay) listen(ctx context.Context) {
	for ctx.Err() == nil {
		err := r.listenOnce(ctx)
		if ctx.Err() != nil {
			return
		}
		r.o.Log.Warn("outbox relay: listen", "schema", r.o.Schema, "err", fmt.Sprint(err))
		sleepCtx(ctx, time.Second)
	}
}

func (r *Relay) listenOnce(ctx context.Context) error {
	conn, err := pgx.ConnectConfig(ctx, r.o.Pool.Config().ConnConfig.Copy())
	if err != nil {
		return err
	}
	defer func() { _ = conn.Close(context.WithoutCancel(ctx)) }()
	if _, err := conn.Exec(ctx, "LISTEN "+pgx.Identifier{r.channel}.Sanitize()); err != nil {
		return err
	}
	for {
		if _, err := conn.WaitForNotification(ctx); err != nil {
			return err
		}
		if r.isLeader() {
			r.poke()
		}
	}
}

// metricsLoop refreshes the backlog gauges (every relay, leader or not: they describe the table).
func (r *Relay) metricsLoop(ctx context.Context) {
	for ctx.Err() == nil {
		qctx, cancel := context.WithTimeout(ctx, 3*time.Second)
		var n, unrouted int64
		var oldest float64
		err := r.o.Pool.QueryRow(qctx, `SELECT count(*), count(*) FILTER (WHERE type <> ALL($1::text[])),
            coalesce(extract(epoch FROM now() - min(created_at)), 0)::float8
          FROM outbox WHERE published_at IS NULL`, r.types).Scan(&n, &unrouted, &oldest)
		cancel()
		if err == nil {
			pendingGauge.WithLabelValues(r.o.Schema).Set(float64(n))
			oldestGauge.WithLabelValues(r.o.Schema).Set(max(oldest, 0))
			if unrouted > 0 && r.isLeader() {
				r.o.Log.Error("outbox relay: rows of a type without a route stay pending", "schema", r.o.Schema, "rows", unrouted)
			}
		} else if ctx.Err() == nil {
			r.o.Log.Warn("outbox relay: backlog metrics", "err", err.Error())
		}
		sleepCtx(ctx, metricsEvery)
	}
}

type row struct {
	id, key, typ, aggregate, payload string
	traceparent                      *string
	createdAt                        time.Time
}

// publishBatch reads up to BatchSize unpublished rows of a routed type in seq order, produces the routed
// ones (synchronously, all acknowledged) and marks them all published. It returns the rows read.
func (r *Relay) publishBatch(ctx context.Context) (int, error) {
	rows, err := r.o.Pool.Query(ctx, `SELECT id::text, key, type, aggregate, payload::text, traceparent, created_at
      FROM outbox WHERE published_at IS NULL AND type = ANY($1::text[]) ORDER BY seq LIMIT $2`, r.types, BatchSize)
	if err != nil {
		return 0, err
	}
	batch, err := pgx.CollectRows(rows, func(c pgx.CollectableRow) (row, error) {
		var x row
		return x, c.Scan(&x.id, &x.key, &x.typ, &x.aggregate, &x.payload, &x.traceparent, &x.createdAt)
	})
	if err != nil || len(batch) == 0 {
		return 0, err
	}
	ids := make([]string, len(batch))
	topics := make([]string, len(batch))
	msgs := make([]kafkax.Message, 0, len(batch))
	for i, x := range batch {
		ids[i], topics[i] = x.id, r.o.Routes[x.typ]
		if topics[i] == "" {
			continue
		}
		h := map[string]string{
			kafkax.HeaderEventID:    x.id,
			kafkax.HeaderEventType:  x.typ,
			kafkax.HeaderAggregate:  x.aggregate,
			kafkax.HeaderOccurredAt: x.createdAt.UTC().Format("2006-01-02T15:04:05.000Z07:00"),
		}
		if s := Schemas[x.typ]; s != "" {
			h[kafkax.HeaderSchema] = s
		}
		if x.traceparent != nil && *x.traceparent != "" {
			h[kafkax.HeaderTraceParent] = *x.traceparent
		}
		msgs = append(msgs, kafkax.Message{Topic: topics[i], Key: x.key, Value: []byte(x.payload), Headers: h})
	}
	if err := r.o.Producer.PublishSync(ctx, msgs); err != nil {
		return 0, fmt.Errorf("produce %d records: %w", len(msgs), err)
	}
	if r.afterProduce != nil {
		if err := r.afterProduce(); err != nil {
			return 0, err
		}
	}
	// the mark must not be lost to a cancel between produce and here: a short detached context
	mctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 10*time.Second)
	defer cancel()
	if _, err := r.o.Pool.Exec(mctx, `UPDATE outbox o SET published_at = now(), topic = nullif(r.topic, '')
      FROM unnest($1::uuid[], $2::text[]) AS r(id, topic) WHERE o.id = r.id AND o.published_at IS NULL`, ids, topics); err != nil {
		return 0, fmt.Errorf("mark published: %w", err)
	}
	for _, m := range msgs {
		publishedTotal.WithLabelValues(m.Topic).Inc()
	}
	r.published.Add(int64(len(msgs)))
	return len(batch), nil
}

// Retention of published outbox rows and of inbox rows (plan: outbox 7 d after publishing, inbox 14 d, longer
// than any topic's retention).
const (
	OutboxRetention = 7 * 24 * time.Hour
	InboxRetention  = 14 * 24 * time.Hour
	cleanupBatch    = 5000
)

// Cleanup deletes published outbox rows older than OutboxRetention and inbox rows older than InboxRetention,
// in batches of cleanupBatch (short transactions). Unpublished rows are never deleted. For the hourly
// outbox.cleanup periodic task.
func Cleanup(ctx context.Context, pool *pgxpool.Pool) (deleted int64, err error) {
	for _, q := range []struct {
		sql string
		age time.Duration
	}{
		{`DELETE FROM outbox WHERE id IN (SELECT id FROM outbox
           WHERE published_at < now() - make_interval(secs => $1) LIMIT $2)`, OutboxRetention},
		{`DELETE FROM inbox WHERE (consumer, event_id) IN (SELECT consumer, event_id FROM inbox
           WHERE received_at < now() - make_interval(secs => $1) LIMIT $2)`, InboxRetention},
	} {
		for {
			tag, err := pool.Exec(ctx, q.sql, q.age.Seconds(), cleanupBatch)
			if err != nil {
				return deleted, err
			}
			deleted += tag.RowsAffected()
			if tag.RowsAffected() < cleanupBatch {
				break
			}
		}
	}
	return deleted, nil
}
