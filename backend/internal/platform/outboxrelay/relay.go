// Package outboxrelay publishes the outbox table to Kafka (plan services-split, "Outbox and relay"). It runs
// in the process that owns the schema; one relay per schema is the leader (lease row outbox.relay in
// periodic_lease) and the others wait. Publishing is never on a request path: outbox.Add only inserts, and
// with Kafka down the rows stay pending (dticket_outbox_pending grows) until it is back. No NOTIFY: it would
// take a cluster-wide lock at every outbox writer's commit; the relay polls every PollEvery.
//
// Ordering. The relay keeps no cursor. Every batch re-reads the unpublished rows in seq order
// (SELECT … WHERE published_at IS NULL ORDER BY seq, partial index outbox_unpublished), produces them in
// that order and marks them published. Hence:
//   - Per key, Kafka order = commit order: every outbox.Add of a published type follows its key's row lock
//     in its transaction (TestOutboxAddAfterLock), so two transactions of one key are serialized and the
//     second takes its seq (nextval at insert) after the first committed. A snapshot that sees the later
//     row therefore sees the earlier one, and seq order is commit order within the key. Records of one key
//     go to one partition and the idempotent producer keeps their order.
//   - A late commit is never skipped: a row of another key whose transaction took a lower seq but commits
//     after higher rows were published is still unpublished, so the next batch reads it (published late,
//     out of seq order across keys, which Kafka does not order anyway).
//   - Crash between produce and mark: the batch is produced again (same dt-event-id); consumers dedupe.
//     The mark is WHERE published_at IS NULL, so published_at is set once.
//   - Handover: a relay that lost its lease stops before its next batch, and a produce in flight is cut at
//     the end of its lease; one still producing when another takes over only adds duplicates of rows the
//     new leader also produces in seq order.
//   - A record the broker will never take (kafkax.IsPermanent: too large, invalid, topic refused) is parked
//     (parked_at, parked_reason; alert=P1, dticket_outbox_parked). Its key stops at it: the key's later rows
//     wait (on every topic: the relay holds them back, though Kafka itself orders a key only within one
//     topic), every other key keeps moving. Nothing of the key after the parked row is delivered first:
//   - a record over MaxRecordBytes (framing counted) is parked before it is produced;
//   - a batch is produced in chunks of at most ChunkBytes, so each partition gets one record batch per
//     produce call and the broker accepts or rejects it whole (later same-key records fail with it);
//   - records that failed for good are produced again one at a time, in seq order, before anything of
//     their key is marked: only the record that fails alone is parked, and a key stopped there sends no
//     later record (the rest of a rejected partition batch goes through).
//     Unpark: UPDATE outbox SET parked_at = NULL, parked_reason = NULL WHERE id = '<id>' (after fixing the
//     cause); the key then resumes in order.
package outboxrelay

import (
	"context"
	"encoding/json"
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

// Lease and loop timings (plan: lease 10 s, renewed every 3 s; poll every 200 ms).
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
	// MaxRecordBytes bounds one record as recordSize counts it (key, value, headers and their framing, plus
	// the batch header): 4 KiB under the producer's 1 000 012-byte record batch limit (the broker's default
	// max.message.bytes), so the client-side MESSAGE_TOO_LARGE never happens.
	MaxRecordBytes = 1_000_012 - 4096
	// ChunkBytes bounds the records of one produce call (recordSize summed): under one record batch, so no
	// partition gets two batches in one call (one rejected, the next accepted would reorder a key).
	ChunkBytes = 900_000
)

// Options configures New.
type Options struct {
	Pool     *pgxpool.Pool
	Producer *kafkax.Producer
	// Routes maps an outbox type to its topic; "" = drop (marked published, topic NULL). A type that is not
	// in Routes is left pending (dticket_outbox_unrouted).
	Routes map[string]string
	// Schema is the PG schema of the outbox (metric label).
	Schema string
	// Holder names this relay in the lease row (unique per process; default host-pid-random).
	Holder string
	Log    *slog.Logger
}

// Relay is one schema's outbox publisher.
type Relay struct {
	o     Options
	types []string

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
	unroutedGauge  *prometheus.GaugeVec
	parkedGauge    *prometheus.GaugeVec
	publishedTotal *prometheus.CounterVec
)

func registerMetrics() {
	metricsOnce.Do(func() {
		pendingGauge = prometheus.NewGaugeVec(prometheus.GaugeOpts{Name: "dticket_outbox_pending",
			Help: "Unpublished outbox rows of a routed type, parked rows excluded (exported by the leader)."}, []string{"schema"})
		oldestGauge = prometheus.NewGaugeVec(prometheus.GaugeOpts{Name: "dticket_outbox_oldest_pending_seconds",
			Help: "Age of the oldest pending row of dticket_outbox_pending (0 when none)."}, []string{"schema"})
		unroutedGauge = prometheus.NewGaugeVec(prometheus.GaugeOpts{Name: "dticket_outbox_unrouted",
			Help: "Unpublished outbox rows of a type the relay has no route for (never published until one is added)."}, []string{"schema"})
		parkedGauge = prometheus.NewGaugeVec(prometheus.GaugeOpts{Name: "dticket_outbox_parked",
			Help: "Outbox rows the broker refused for good (parked_at): their key is stopped. Alert P1."}, []string{"schema"})
		publishedTotal = prometheus.NewCounterVec(prometheus.CounterOpts{Name: "dticket_relay_published_total",
			Help: "Outbox records the relay published, by topic."}, []string{"topic"})
		metrics.Registry().MustRegister(pendingGauge, oldestGauge, unroutedGauge, parkedGauge, publishedTotal)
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
	return &Relay{o: o, types: types, wake: make(chan struct{}, 1), releaseOnExit: true}
}

// Run publishes until ctx is done, then gives the lease back. It returns nil on ctx cancellation; Kafka and
// PG errors are logged and retried, never returned.
func (r *Relay) Run(ctx context.Context) error {
	var wg sync.WaitGroup
	wg.Add(2)
	go func() { defer wg.Done(); r.leaseLoop(ctx) }()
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

// sleep waits d, or less when a new leadership wakes the relay.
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

// metricsLoop refreshes the backlog gauges on the leader (one query per schema, not per instance); a
// relay that is not the leader exports none.
func (r *Relay) metricsLoop(ctx context.Context) {
	exported := false
	for ctx.Err() == nil {
		if !r.isLeader() {
			if exported {
				for _, g := range []*prometheus.GaugeVec{pendingGauge, oldestGauge, unroutedGauge, parkedGauge} {
					g.DeleteLabelValues(r.o.Schema)
				}
				exported = false
			}
			sleepCtx(ctx, metricsEvery)
			continue
		}
		qctx, cancel := context.WithTimeout(ctx, 3*time.Second)
		var pending, unrouted, parked int64
		var oldest float64
		err := r.o.Pool.QueryRow(qctx, `SELECT
            count(*) FILTER (WHERE type = ANY($1::text[]) AND parked_at IS NULL),
            count(*) FILTER (WHERE type <> ALL($1::text[])),
            count(*) FILTER (WHERE parked_at IS NOT NULL),
            coalesce(extract(epoch FROM now() - min(created_at) FILTER (WHERE type = ANY($1::text[]) AND parked_at IS NULL)), 0)::float8
          FROM outbox WHERE published_at IS NULL`, r.types).Scan(&pending, &unrouted, &parked, &oldest)
		cancel()
		if err == nil {
			pendingGauge.WithLabelValues(r.o.Schema).Set(float64(pending))
			oldestGauge.WithLabelValues(r.o.Schema).Set(max(oldest, 0))
			unroutedGauge.WithLabelValues(r.o.Schema).Set(float64(unrouted))
			parkedGauge.WithLabelValues(r.o.Schema).Set(float64(parked))
			exported = true
			if unrouted > 0 {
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
	seq                              int64
	traceparent                      *string
	createdAt                        time.Time
	headers                          []byte // outbox.headers (jsonb), nil when NULL
}

// readBatchSQL: the unpublished rows of a routed type in seq order, minus every row at or after a parked row
// of its key (outbox_parked: only parked rows are indexed).
const readBatchSQL = `SELECT o.id::text, o.seq, o.key, o.type, o.aggregate, o.payload::text, o.traceparent, o.created_at, o.headers
  FROM outbox o WHERE o.published_at IS NULL AND o.type = ANY($1::text[])
   AND NOT EXISTS (SELECT 1 FROM outbox p WHERE p.parked_at IS NOT NULL AND p.published_at IS NULL
                     AND p.key = o.key AND p.seq <= o.seq)
  ORDER BY o.seq LIMIT $2`

// parked is a row the broker will never take.
type parked struct{ id, key, reason string }

// item is one routed row of a batch and its record.
type item struct {
	x row
	m kafkax.Message
}

// publishBatch reads up to BatchSize publishable rows in seq order, produces the routed ones in chunks
// (synchronously, all acknowledged), parks the records refused for good and marks the rest published. A
// parked record stops its key for the rest of the batch (and for later batches: readBatchSQL). It returns
// the rows read.
func (r *Relay) publishBatch(ctx context.Context) (int, error) {
	rows, err := r.o.Pool.Query(ctx, readBatchSQL, r.types, BatchSize)
	if err != nil {
		return 0, err
	}
	batch, err := pgx.CollectRows(rows, func(c pgx.CollectableRow) (row, error) {
		var x row
		return x, c.Scan(&x.id, &x.seq, &x.key, &x.typ, &x.aggregate, &x.payload, &x.traceparent, &x.createdAt, &x.headers)
	})
	if err != nil || len(batch) == 0 {
		return 0, err
	}
	var park []parked
	stopped := map[string]bool{} // keys parked in this batch, or held back by a failed record: later rows wait
	var ids, topics []string     // rows to mark published (dropped ones: topic "")
	var items []item
	for _, x := range batch {
		if stopped[x.key] {
			continue
		}
		topic := r.o.Routes[x.typ]
		if topic == "" {
			ids, topics = append(ids, x.id), append(topics, "")
			continue
		}
		m, refused, herr := message(topic, r.o.Schema, x)
		if herr != nil || len(refused) > 0 {
			r.o.Log.Error("outbox relay: outbox.headers refused, record published without them", "schema", r.o.Schema,
				"id", x.id, "key", x.key, "refused", refused, "err", herr)
		}
		if n := recordSize(m); n > MaxRecordBytes {
			park = append(park, parked{x.id, x.key, fmt.Sprintf("record of %d bytes exceeds %d", n, MaxRecordBytes)})
			stopped[x.key] = true
			continue
		}
		items = append(items, item{x, m})
	}
	// a produce in flight never outlives this relay's lease
	pctx, cancel := context.WithDeadline(ctx, time.Unix(0, r.leaderUntil.Load()))
	defer cancel()
	var failed error
	var sent []string // topics of the records produced and marked
	for start := 0; start < len(items) && failed == nil; {
		end, size := start, 0
		for end < len(items) && (end == start || size+recordSize(items[end].m) <= ChunkBytes) {
			size += recordSize(items[end].m)
			end++
		}
		chunk := make([]item, 0, end-start)
		for _, it := range items[start:end] {
			if !stopped[it.x.key] {
				chunk = append(chunk, it)
			}
		}
		start = end
		msgs := make([]kafkax.Message, len(chunk))
		for i, it := range chunk {
			msgs[i] = it.m
		}
		errs := r.o.Producer.PublishEach(pctx, msgs)
		for i, it := range chunk {
			err := errs[i]
			if stopped[it.x.key] {
				continue // after a parked / failed record of its key: not marked, produced again later
			}
			if kafkax.IsPermanent(err) {
				// maybe only its partition batch was refused (another record): alone, in seq order
				err = r.o.Producer.PublishEach(pctx, msgs[i:i+1])[0]
				if kafkax.IsPermanent(err) {
					park = append(park, parked{it.x.id, it.x.key, err.Error()})
					stopped[it.x.key] = true
					continue
				}
			}
			if err != nil {
				if failed == nil {
					failed = err
				}
				stopped[it.x.key] = true
				continue
			}
			ids, topics = append(ids, it.x.id), append(topics, it.m.Topic)
			sent = append(sent, it.m.Topic)
		}
	}
	if failed == nil && r.afterProduce != nil {
		if err := r.afterProduce(); err != nil {
			return 0, err
		}
	}
	// what was delivered is marked even when a later chunk failed (fewer duplicates); the mark must not be
	// lost to a cancel between produce and here: a short detached context
	mctx, mcancel := context.WithTimeout(context.WithoutCancel(ctx), 10*time.Second)
	defer mcancel()
	if len(ids) > 0 {
		if _, err := r.o.Pool.Exec(mctx, `UPDATE outbox o SET published_at = now(), topic = nullif(r.topic, '')
          FROM unnest($1::uuid[], $2::text[]) AS r(id, topic) WHERE o.id = r.id AND o.published_at IS NULL`, ids, topics); err != nil {
			return 0, fmt.Errorf("mark published: %w", err)
		}
	}
	for _, p := range park {
		if _, err := r.o.Pool.Exec(mctx, `UPDATE outbox SET parked_at = now(), parked_reason = left($2, 500)
          WHERE id = $1 AND published_at IS NULL AND parked_at IS NULL`, p.id, p.reason); err != nil {
			return 0, fmt.Errorf("park %s: %w", p.id, err)
		}
		r.o.Log.Error("outbox relay: record parked, its key is stopped", "alert", "P1", "schema", r.o.Schema,
			"id", p.id, "key", p.key, "reason", p.reason,
			"unpark", "UPDATE outbox SET parked_at = NULL, parked_reason = NULL WHERE id = '"+p.id+"'")
	}
	for _, t := range sent {
		publishedTotal.WithLabelValues(t).Inc()
	}
	r.published.Add(int64(len(sent)))
	if failed != nil { // the rest is produced again (consumers dedupe on dt-event-id)
		return 0, fmt.Errorf("produce: %w", failed)
	}
	return len(batch), nil
}

// message is the Kafka record of x on topic (the plan's envelope) and the names of the x.headers keys it
// refused (not allow-listed, or a value that is not a non-empty string); err is set when x.headers is not a
// JSON object of strings (none of it is used). A fixed header always wins over the column.
func message(topic, schema string, x row) (m kafkax.Message, refused []string, err error) {
	h := map[string]string{
		kafkax.HeaderEventID:    x.id,
		kafkax.HeaderEventType:  x.typ,
		kafkax.HeaderAggregate:  x.aggregate,
		kafkax.HeaderOccurredAt: x.createdAt.UTC().Format("2006-01-02T15:04:05.000Z07:00"),
		kafkax.HeaderSeq:        strconv.FormatInt(x.seq, 10),
		kafkax.HeaderSeqSrc:     schema,
	}
	if s := Schemas[x.typ]; s != "" {
		h[kafkax.HeaderSchema] = s
	}
	if x.traceparent != nil && *x.traceparent != "" {
		h[kafkax.HeaderTraceParent] = *x.traceparent
	}
	if len(x.headers) > 0 {
		var extra map[string]any
		if err = json.Unmarshal(x.headers, &extra); err != nil {
			err = fmt.Errorf("outbox.headers: %w", err)
		}
		for k, v := range extra {
			if s, ok := v.(string); !ok || s == "" || !kafkax.OutboxHeaderAllowed(k) {
				refused = append(refused, k)
				continue
			}
			if _, fixed := h[k]; !fixed {
				h[k] = v.(string)
			}
		}
		sort.Strings(refused)
	}
	return kafkax.Message{Topic: topic, Key: x.key, Value: []byte(x.payload), Headers: h}, refused, err
}

// recordSize is m's size in a record batch, rounded up: key, value, header keys and values, a varint
// length for each (≤ 5 bytes), the record's own framing (≤ 32 bytes) and a record batch header (61 bytes).
func recordSize(m kafkax.Message) int {
	n := 61 + 32 + len(m.Key) + 5 + len(m.Value) + 5 + 5
	for k, v := range m.Headers {
		n += len(k) + 5 + len(v) + 5
	}
	return n
}

// Retention of published outbox rows and of inbox rows (plan: outbox 7 d after publishing, inbox 14 d, longer
// than any topic's retention).
const (
	OutboxRetention = 7 * 24 * time.Hour
	InboxRetention  = 14 * 24 * time.Hour
	cleanupBatch    = 5000
)

// Cleanup deletes published outbox rows older than OutboxRetention (index outbox_published) and inbox rows
// older than InboxRetention (inbox_received), in batches of cleanupBatch (short transactions). Unpublished
// and parked rows are never deleted. For the hourly outbox.cleanup periodic task.
func Cleanup(ctx context.Context, pool *pgxpool.Pool) (deleted int64, err error) {
	for _, q := range []struct {
		sql string
		age time.Duration
	}{
		{`DELETE FROM outbox WHERE id IN (SELECT id FROM outbox
           WHERE published_at IS NOT NULL AND published_at < now() - make_interval(secs => $1) LIMIT $2)`, OutboxRetention},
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
