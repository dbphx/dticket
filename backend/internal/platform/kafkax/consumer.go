package kafkax

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"math/rand/v2"
	"sync"
	"time"

	"github.com/prometheus/client_golang/prometheus"
	"github.com/twmb/franz-go/pkg/kadm"
	"github.com/twmb/franz-go/pkg/kgo"

	"github.com/dticket/backend/internal/platform/metrics"
)

// MaxTries is how many times a record is handled before it goes to the DLQ (DLQ groups) or the
// partition blocks (blocking groups).
const MaxTries = 5

// DefaultBackoff is the wait before tries 2..MaxTries (±20 % jitter); DefaultBlockedRetry the wait between
// the tries of a blocked partition, forever.
var (
	DefaultBackoff      = []time.Duration{100 * time.Millisecond, 500 * time.Millisecond, 2 * time.Second, 5 * time.Second}
	DefaultBlockedRetry = 10 * time.Second
)

// ConsumerConfig configures NewConsumer. Exactly one of DLQ and Blocking is set (Consumer groups table).
type ConsumerConfig struct {
	Brokers  []string
	Security Security // zero = plaintext
	Group    string
	Topics   []string
	// DLQ: after MaxTries failures (at once on ErrPermanent) the record is written to DLQTopic(Group) with
	// the dt-dlq-* headers, then its offset is committed and the partition moves on.
	DLQ bool
	// Blocking: after MaxTries failures (at once on ErrPermanent) the partition blocks: the record is retried
	// every BlockedRetry until it succeeds, later records of the partition wait, and
	// dticket_kafka_consumer_blocked{group} is 1 (alert P1). For state projections, where skipping a record
	// (a cancel, a block) is worse than stopping.
	Blocking bool
	// Handle applies one record. It must be idempotent (Inbox or a version guard in the effect's
	// transaction): the offset is committed after it returns nil, so a crash in between redelivers. Its error
	// is logged and, for a DLQ group, kept in the DLQ record's dt-dlq-error: it must not carry PII.
	Handle func(ctx context.Context, r Record) error
	Log    *slog.Logger

	// StartLookback: a group without committed offsets starts at the first record stamped at or after
	// now − StartLookback (and an out-of-range offset resets there too); 0 = the topic's start. Committed offsets
	// always win. For a group that only needs recent records (waitingroom.orders: replaying days of order.paid
	// would hold live releases back behind the backlog).
	StartLookback time.Duration

	Backoff      []time.Duration // waits before tries 2..MaxTries; nil = DefaultBackoff (tests shorten it)
	BlockedRetry time.Duration   // 0 = DefaultBlockedRetry
}

// Consumer runs one consumer group member. Records of one partition are handled one at a time in offset
// order (per-key order); partitions run in parallel, one goroutine each. A partition with a batch in
// progress is paused, so a record that is being retried holds back only its own partition, and a
// rebalance never waits for a handler beyond its cancellation.
type Consumer struct {
	cfg ConsumerConfig
	log *slog.Logger

	cl      *kgo.Client
	runCtx  context.Context
	mu      sync.Mutex
	workers map[topicPartition]*worker
	ran     bool
}

type topicPartition struct {
	topic     string
	partition int32
}

type worker struct {
	cancel  context.CancelFunc
	done    chan struct{}
	recs    chan []*kgo.Record
	pending *kgo.Record // last finished record not yet committed, read after done
}

var (
	metricsOnce    sync.Once
	blockedGauge   *prometheus.GaugeVec
	dlqCounter     *prometheus.CounterVec
	retriesCounter *prometheus.CounterVec

	blockedMu sync.Mutex
	blocked   = map[string]int{} // group → partitions blocked in this process
)

func registerMetrics() {
	metricsOnce.Do(func() {
		blockedGauge = prometheus.NewGaugeVec(prometheus.GaugeOpts{Name: "dticket_kafka_consumer_blocked",
			Help: "1 while a partition of the blocking consumer group cannot move past a failing record (alert P1)."},
			[]string{"group"})
		dlqCounter = prometheus.NewCounterVec(prometheus.CounterOpts{Name: "dticket_kafka_dlq_total",
			Help: "Records the consumer group moved to its DLQ topic."}, []string{"group"})
		retriesCounter = prometheus.NewCounterVec(prometheus.CounterOpts{Name: "dticket_kafka_consumer_retries_total",
			Help: "Failed handler calls that were retried."}, []string{"group"})
		metrics.Registry().MustRegister(blockedGauge, dlqCounter, retriesCounter)
	})
}

// NewConsumer validates c. Nothing connects before Run.
func NewConsumer(c ConsumerConfig) (*Consumer, error) {
	switch {
	case len(c.Brokers) == 0:
		return nil, errors.New("kafkax: consumer needs brokers")
	case c.Group == "":
		return nil, errors.New("kafkax: consumer needs a group")
	case len(c.Topics) == 0:
		return nil, errors.New("kafkax: consumer needs topics")
	case c.Handle == nil:
		return nil, errors.New("kafkax: consumer needs a handler")
	case c.DLQ == c.Blocking:
		return nil, fmt.Errorf("kafkax: group %s: set exactly one of DLQ and Blocking", c.Group)
	}
	if c.Backoff == nil {
		c.Backoff = DefaultBackoff
	}
	if len(c.Backoff) < MaxTries-1 {
		return nil, fmt.Errorf("kafkax: group %s: Backoff needs %d waits", c.Group, MaxTries-1)
	}
	if c.BlockedRetry <= 0 {
		c.BlockedRetry = DefaultBlockedRetry
	}
	log := c.Log
	if log == nil {
		log = slog.Default()
	}
	registerMetrics()
	setBlocked(c.Group, 0)
	return &Consumer{cfg: c, log: log.With("group", c.Group), workers: map[topicPartition]*worker{}}, nil
}

// WithSecurity returns c with the client security s (zero = plaintext).
func (c ConsumerConfig) WithSecurity(s Security) ConsumerConfig {
	c.Security = s
	return c
}

// Run joins the group and consumes until ctx is done, then commits what was handled, leaves the group and
// returns nil. A Consumer runs once.
func (c *Consumer) Run(ctx context.Context) error {
	c.mu.Lock()
	if c.ran {
		c.mu.Unlock()
		return errors.New("kafkax: consumer already ran")
	}
	c.ran, c.runCtx = true, ctx
	c.mu.Unlock()

	secOpts, err := c.cfg.Security.Opts()
	if err != nil {
		return err
	}
	cl, err := kgo.NewClient(append(secOpts,
		kgo.SeedBrokers(c.cfg.Brokers...),
		kgo.ClientID(c.cfg.Group),
		kgo.ConsumerGroup(c.cfg.Group),
		kgo.ConsumeTopics(c.cfg.Topics...),
		kgo.ConsumeResetOffset(c.resetOffset()), // a new group: the topic's start, or StartLookback before now
		kgo.Balancers(kgo.CooperativeStickyBalancer()),
		kgo.DisableAutoCommit(),
		// Ownership cannot change between PollFetches and AllowRebalance: every polled batch reaches the worker
		// of the ownership it was fetched under (a revoke then cancels that worker and drops it), never a worker
		// of a later assignment of the same partition, which starts from the committed offset.
		kgo.BlockRebalanceOnPoll(),
		kgo.OnPartitionsAssigned(c.assigned),
		kgo.OnPartitionsRevoked(c.revoked),
		kgo.OnPartitionsLost(c.revoked),
		kgo.FetchMaxWait(500*time.Millisecond),
		kgo.RequiredAcks(kgo.AllISRAcks()), // DLQ records
		kgo.RecordDeliveryTimeout(DeliveryTimeout),
		kgo.ProducerLinger(0),
	)...)
	if err != nil {
		return err
	}
	c.cl = cl
	defer func() {
		c.mu.Lock()
		all := make([]topicPartition, 0, len(c.workers))
		for t := range c.workers {
			all = append(all, t)
		}
		c.mu.Unlock()
		c.stop(all) // commits the finished records
		cl.Close()  // leaves the group
	}()

	for {
		fetches := cl.PollFetches(ctx)
		if ctx.Err() != nil || fetches.IsClientClosed() {
			cl.AllowRebalance()
			return nil
		}
		fetches.EachError(func(t string, p int32, err error) {
			if !errors.Is(err, context.Canceled) {
				c.log.Warn("kafka fetch", "topic", t, "partition", p, "err", err)
			}
		})
		fetches.EachPartition(func(p kgo.FetchTopicPartition) {
			if len(p.Records) > 0 {
				c.dispatch(topicPartition{p.Topic, p.Partition}, p.Records)
			}
		})
		cl.AllowRebalance() // dispatch never waits, so a rebalance is held back only for this loop
	}
}

// resetOffset is where a partition without a committed offset starts.
func (c *Consumer) resetOffset() kgo.Offset {
	if c.cfg.StartLookback > 0 {
		return kgo.NewOffset().AfterMilli(time.Now().Add(-c.cfg.StartLookback).UnixMilli())
	}
	return kgo.NewOffset().AtStart()
}

// dispatch hands a batch to its partition's worker and pauses the partition until the worker is done with
// it. Records of a partition this member no longer owns are dropped: the new owner reads them from the
// committed offset.
func (c *Consumer) dispatch(t topicPartition, recs []*kgo.Record) {
	c.mu.Lock()
	w := c.workers[t]
	c.mu.Unlock()
	if w == nil {
		return
	}
	c.cl.PauseFetchPartitions(map[string][]int32{t.topic: {t.partition}})
	select {
	case w.recs <- recs: // buffer 1 and the partition is paused while a batch is out: never waits
	case <-w.done:
	}
}

func (c *Consumer) assigned(_ context.Context, cl *kgo.Client, ps map[string][]int32) {
	c.mu.Lock()
	defer c.mu.Unlock()
	for topic, parts := range ps {
		for _, p := range parts {
			t := topicPartition{topic, p}
			if c.workers[t] != nil {
				continue
			}
			ctx, cancel := context.WithCancel(c.runCtx)
			w := &worker{cancel: cancel, done: make(chan struct{}), recs: make(chan []*kgo.Record, 1)}
			c.workers[t] = w
			go c.work(ctx, t, w)
		}
	}
	cl.ResumeFetchPartitions(ps) // a pause left from an earlier ownership
}

func (c *Consumer) revoked(_ context.Context, _ *kgo.Client, ps map[string][]int32) {
	var ts []topicPartition
	for topic, parts := range ps {
		for _, p := range parts {
			ts = append(ts, topicPartition{topic, p})
		}
	}
	c.stop(ts)
}

// stop cancels the workers of ts, waits for them and commits what they finished.
func (c *Consumer) stop(ts []topicPartition) {
	c.mu.Lock()
	var ws []*worker
	for _, t := range ts {
		if w := c.workers[t]; w != nil {
			ws = append(ws, w)
			delete(c.workers, t)
		}
	}
	c.mu.Unlock()
	for _, w := range ws {
		w.cancel()
	}
	var pending []*kgo.Record
	for _, w := range ws {
		<-w.done
		if w.pending != nil {
			pending = append(pending, w.pending)
		}
	}
	if len(pending) > 0 {
		c.commit(pending...)
	}
}

func (c *Consumer) commit(rs ...*kgo.Record) {
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	if err := c.cl.CommitRecords(ctx, rs...); err != nil {
		c.log.Warn("kafka commit", "err", err) // the records are redelivered: handlers are idempotent
	}
}

func (c *Consumer) work(ctx context.Context, t topicPartition, w *worker) {
	defer close(w.done)
	for {
		select {
		case <-ctx.Done():
			return
		case recs := <-w.recs:
			flush := func() {
				if w.pending != nil {
					c.commit(w.pending)
					w.pending = nil
				}
			}
			for _, r := range recs {
				if !c.handle(ctx, r, flush) {
					return // cancelled: r is not finished; stop commits w.pending
				}
				w.pending = r
			}
			flush()
			c.cl.ResumeFetchPartitions(map[string][]int32{t.topic: {t.partition}})
		}
	}
}

// handle runs the handler on kr until it is finished (handled, or written to the DLQ); false when ctx ends
// first. flush commits the records finished before kr; it runs before every wait, so a long retry does not
// leave finished records uncommitted.
func (c *Consumer) handle(ctx context.Context, kr *kgo.Record, flush func()) bool {
	r := fromKgo(kr)
	hctx := ExtractTrace(ctx, r)
	blocked := false
	defer func() {
		if blocked {
			setBlocked(c.cfg.Group, -1)
		}
	}()
	for try := 1; ; try++ {
		err := c.call(hctx, r)
		if err == nil {
			if blocked {
				c.log.Info("kafka partition unblocked", "topic", r.Topic, "partition", r.Partition, "offset", r.Offset)
			}
			return true
		}
		if ctx.Err() != nil {
			return false
		}
		final := errors.Is(err, ErrPermanent) || try >= MaxTries
		if c.cfg.DLQ && final {
			return c.toDLQ(ctx, r, err)
		}
		retriesCounter.WithLabelValues(c.cfg.Group).Inc()
		wait := c.cfg.BlockedRetry
		switch {
		case final && !blocked:
			blocked = true
			setBlocked(c.cfg.Group, 1)
			c.log.Error("kafka partition blocked", "alert", "P1", "topic", r.Topic, "partition", r.Partition,
				"offset", r.Offset, "event_id", r.EventID(), "tries", try, "err", err)
		case !final:
			wait = jitter(c.cfg.Backoff[try-1])
			c.log.Warn("kafka handler failed, retrying", "topic", r.Topic, "partition", r.Partition,
				"offset", r.Offset, "event_id", r.EventID(), "try", try, "err", err)
		}
		flush()
		if !sleep(ctx, wait) {
			return false
		}
	}
}

// call runs the handler; a panic is a failure of that try.
func (c *Consumer) call(ctx context.Context, r Record) (err error) {
	defer func() {
		if p := recover(); p != nil {
			err = fmt.Errorf("kafkax: handler panic: %v", p)
		}
	}()
	return c.cfg.Handle(ctx, r)
}

// toDLQ writes r to the group's DLQ topic, retrying until it is acknowledged (a record is never dropped).
func (c *Consumer) toDLQ(ctx context.Context, r Record, cause error) bool {
	m := dlqMessage(DLQTopic(c.cfg.Group), r, cause)
	for try := 0; ; try++ {
		err := c.cl.ProduceSync(ctx, toKgo(m)).FirstErr()
		if err == nil {
			dlqCounter.WithLabelValues(c.cfg.Group).Inc()
			c.log.Error("kafka record moved to DLQ", "alert", "P1", "dlq", m.Topic, "topic", r.Topic, "partition", r.Partition,
				"offset", r.Offset, "event_id", r.EventID(), "err", cause)
			return true
		}
		if ctx.Err() != nil {
			return false
		}
		c.log.Error("kafka DLQ write failed", "dlq", m.Topic, "err", err)
		if !sleep(ctx, jitter(c.cfg.Backoff[min(try, len(c.cfg.Backoff)-1)])) {
			return false
		}
	}
}

// setBlocked adds d to the blocked partitions of group and exports 1 while any is blocked.
func setBlocked(group string, d int) {
	blockedMu.Lock()
	defer blockedMu.Unlock()
	blocked[group] += d
	v := 0.0
	if blocked[group] > 0 {
		v = 1
	}
	blockedGauge.WithLabelValues(group).Set(v)
}

// jitter is d ± 20 %.
func jitter(d time.Duration) time.Duration {
	return time.Duration(float64(d) * (0.8 + 0.4*rand.Float64()))
}

func sleep(ctx context.Context, d time.Duration) bool {
	t := time.NewTimer(d)
	defer t.Stop()
	select {
	case <-ctx.Done():
		return false
	case <-t.C:
		return true
	}
}

// ReplayDLQ re-publishes the records of group's DLQ topic, from offset from (each partition; < 0 = the
// start) up to the end offsets at the time of the call, to their original topic (dt-dlq-topic) with their
// original key, value and headers (the dt-dlq-* headers dropped). The DLQ records stay; the group's
// handlers dedupe, so a replay is always safe. n is the number of records re-published.
func ReplayDLQ(ctx context.Context, brokers []string, sec Security, group string, from int64, log *slog.Logger) (n int, err error) {
	if log == nil {
		log = slog.Default()
	}
	topic := DLQTopic(group)
	secOpts, err := sec.Opts()
	if err != nil {
		return 0, err
	}
	admCl, err := kgo.NewClient(append(secOpts, kgo.SeedBrokers(brokers...))...)
	if err != nil {
		return 0, err
	}
	defer admCl.Close()
	adm := kadm.NewClient(admCl)
	ends, err := adm.ListEndOffsets(ctx, topic)
	if err == nil {
		err = ends.Error()
	}
	if err != nil {
		return 0, fmt.Errorf("end offsets %s: %w", topic, err)
	}
	start := kgo.NewOffset().AtStart()
	if from >= 0 {
		start = kgo.NewOffset().At(from)
	}
	want := map[int32]int64{} // partition → end offset still to reach
	parts := map[int32]kgo.Offset{}
	ends.Each(func(o kadm.ListedOffset) {
		if o.Offset > max(from, 0) {
			want[o.Partition] = o.Offset
			parts[o.Partition] = start
		}
	})
	if len(want) == 0 {
		return 0, nil
	}
	cl, err := kgo.NewClient(append(secOpts, kgo.SeedBrokers(brokers...),
		kgo.ConsumePartitions(map[string]map[int32]kgo.Offset{topic: parts}),
		kgo.RequiredAcks(kgo.AllISRAcks()), kgo.RecordDeliveryTimeout(DeliveryTimeout), kgo.ProducerLinger(0))...)
	if err != nil {
		return 0, err
	}
	defer cl.Close()
	for len(want) > 0 {
		fetches := cl.PollFetches(ctx)
		if ctx.Err() != nil {
			return n, ctx.Err()
		}
		if err := fetches.Err0(); err != nil {
			return n, err
		}
		var out []*kgo.Record
		var perr error
		fetches.EachRecord(func(kr *kgo.Record) {
			end, ok := want[kr.Partition]
			if !ok || kr.Offset >= end || perr != nil {
				return
			}
			m, err := replayMessage(fromKgo(kr))
			if err != nil {
				perr = err
				return
			}
			out = append(out, toKgo(m))
			if kr.Offset+1 >= end {
				delete(want, kr.Partition)
			}
		})
		if perr != nil {
			return n, perr
		}
		if err := cl.ProduceSync(ctx, out...).FirstErr(); err != nil {
			return n, fmt.Errorf("re-publish: %w", err)
		}
		n += len(out)
	}
	log.Info("dlq replayed", "dlq", topic, "records", n)
	return n, nil
}
