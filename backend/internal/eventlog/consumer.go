package eventlog

import (
	"context"
	"errors"
	"log/slog"
	"sync"
	"sync/atomic"
	"time"

	"github.com/twmb/franz-go/pkg/kgo"

	"github.com/dticket/backend/internal/platform/kafkax"
)

// Group is the consumer group of the service.
const Group = "eventlog"

// Sink stores a batch (Store; a fake in tests). nil = acknowledged: only then are the offsets committed.
type Sink interface {
	Insert(ctx context.Context, rows []Row, rejected []Rejected) error
}

// ConsumerConfig configures NewConsumer.
type ConsumerConfig struct {
	Brokers  []string
	Security kafkax.Security // zero = plaintext
	Group    string          // "" = Group
	Topics   []string        // nil = Topics()
	Sink     Sink
	Log      *slog.Logger

	// MaxRows and FlushInterval: a partition's batch is stored when it holds MaxRows records or FlushInterval
	// after its first record, whichever comes first (0 = 5 000 and 1 s).
	MaxRows       int
	FlushInterval time.Duration
	// Backoff are the waits after a failed insert; the last one repeats until the insert succeeds
	// (nil = 200 ms, 1 s, 5 s, 15 s).
	Backoff []time.Duration
	// InsertTimeout bounds one insert (0 = 30 s); FinalTimeout the single insert of a partition that is being
	// revoked or of a shutdown (0 = 5 s).
	InsertTimeout time.Duration
	FinalTimeout  time.Duration
}

// DefaultBackoff are the waits after a failed insert.
var DefaultBackoff = []time.Duration{200 * time.Millisecond, time.Second, 5 * time.Second, 15 * time.Second}

func (c *ConsumerConfig) defaults() {
	if c.Group == "" {
		c.Group = Group
	}
	if c.Topics == nil {
		c.Topics = Topics()
	}
	if c.MaxRows <= 0 {
		c.MaxRows = 5000
	}
	if c.FlushInterval <= 0 {
		c.FlushInterval = time.Second
	}
	if len(c.Backoff) == 0 {
		c.Backoff = DefaultBackoff
	}
	if c.InsertTimeout <= 0 {
		c.InsertTimeout = 30 * time.Second
	}
	if c.FinalTimeout <= 0 {
		c.FinalTimeout = 5 * time.Second
	}
	if c.Log == nil {
		c.Log = slog.Default()
	}
}

// Consumer is one member of the group. Each assigned partition has a batcher (one goroutine): records are
// stored in offset order, a partition whose insert is failing holds back only itself (it is paused; Kafka's
// retention is the buffer), and the offset of a record is committed only after ClickHouse acknowledged the
// batch it is in. Delivery is at-least-once: a crash or a rebalance between the insert and the commit stores
// the batch again, and the tables collapse it.
type Consumer struct {
	cfg ConsumerConfig
	log *slog.Logger

	mu       sync.Mutex
	cl       *kgo.Client
	runCtx   context.Context
	batchers map[topicPartition]*batcher
	ran      bool
}

type topicPartition struct {
	topic     string
	partition int32
}

// NewConsumer validates c. Nothing connects before Run.
func NewConsumer(c ConsumerConfig) (*Consumer, error) {
	c.defaults()
	switch {
	case len(c.Brokers) == 0:
		return nil, errors.New("eventlog: consumer needs brokers")
	case len(c.Topics) == 0:
		return nil, errors.New("eventlog: consumer needs topics")
	case c.Sink == nil:
		return nil, errors.New("eventlog: consumer needs a sink")
	}
	registerMetrics()
	return &Consumer{cfg: c, log: c.Log.With("group", c.Group), batchers: map[topicPartition]*batcher{}}, nil
}

// Ping checks that a broker answers (readiness). Before Run has a client it fails.
func (c *Consumer) Ping(ctx context.Context) error {
	c.mu.Lock()
	cl := c.cl
	c.mu.Unlock()
	if cl == nil {
		return errors.New("kafka client not started")
	}
	return cl.Ping(ctx)
}

// Run joins the group and consumes until ctx is done; then every partition stores what it holds (one try),
// commits, and the member leaves the group. A Consumer runs once.
func (c *Consumer) Run(ctx context.Context) error {
	c.mu.Lock()
	if c.ran {
		c.mu.Unlock()
		return errors.New("eventlog: consumer already ran")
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
		kgo.ConsumeResetOffset(kgo.NewOffset().AtStart()), // a new group reads everything Kafka still has
		kgo.Balancers(kgo.CooperativeStickyBalancer()),
		kgo.DisableAutoCommit(),
		// ownership cannot change between a poll and its dispatch: a polled batch always reaches the batcher of
		// the ownership it was fetched under (kafkax.Consumer has the same rule)
		kgo.BlockRebalanceOnPoll(),
		kgo.OnPartitionsAssigned(c.assigned),
		kgo.OnPartitionsRevoked(c.revoked),
		kgo.OnPartitionsLost(c.lost),
		kgo.FetchMaxWait(500*time.Millisecond),
	)...)
	if err != nil {
		return err
	}
	c.mu.Lock()
	c.cl = cl
	c.mu.Unlock()
	defer func() {
		c.mu.Lock()
		all := make([]topicPartition, 0, len(c.batchers))
		for t := range c.batchers {
			all = append(all, t)
		}
		c.mu.Unlock()
		c.stop(all, false) // the final insert and commit of every partition
		cl.Close()         // leaves the group
	}()
	c.log.Info("eventlog consumer running", "topics", len(c.cfg.Topics), "max_rows", c.cfg.MaxRows, "flush", c.cfg.FlushInterval.String())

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
				c.dispatch(topicPartition{p.Topic, p.Partition}, p.Records, p.HighWatermark)
			}
		})
		cl.AllowRebalance() // dispatch never waits, so a rebalance is held back only for this loop
	}
}

// dispatch hands a fetched chunk to its partition's batcher and pauses the partition until the batcher has
// taken it (and, when its batch is full, stored it). Records of a partition this member no longer owns are
// dropped: the new owner reads them from the committed offset.
func (c *Consumer) dispatch(t topicPartition, recs []*kgo.Record, highWatermark int64) {
	c.mu.Lock()
	b := c.batchers[t]
	c.mu.Unlock()
	if b == nil {
		return
	}
	b.highWatermark.Store(highWatermark)
	c.cl.PauseFetchPartitions(map[string][]int32{t.topic: {t.partition}})
	select {
	case b.recs <- recs: // buffer 1 and the partition is paused while a chunk is out: never waits
	case <-b.done:
	}
}

func (c *Consumer) assigned(_ context.Context, cl *kgo.Client, ps map[string][]int32) {
	c.mu.Lock()
	defer c.mu.Unlock()
	for topic, parts := range ps {
		for _, p := range parts {
			t := topicPartition{topic, p}
			if c.batchers[t] != nil {
				continue
			}
			ctx, cancel := context.WithCancel(c.runCtx)
			b := newBatcher(t, &c.cfg, c.log, c.commit, func() { cl.ResumeFetchPartitions(map[string][]int32{topic: {p}}) })
			b.cancel = cancel
			c.batchers[t] = b
			go b.run(ctx)
		}
	}
	cl.ResumeFetchPartitions(ps) // a pause left from an earlier ownership
}

func (c *Consumer) revoked(_ context.Context, _ *kgo.Client, ps map[string][]int32) {
	c.stop(flatten(ps), false)
}

// lost: the partitions already belong to another member (session expired): nothing may be committed for them.
func (c *Consumer) lost(_ context.Context, _ *kgo.Client, ps map[string][]int32) {
	c.stop(flatten(ps), true)
}

func flatten(ps map[string][]int32) []topicPartition {
	var ts []topicPartition
	for topic, parts := range ps {
		for _, p := range parts {
			ts = append(ts, topicPartition{topic, p})
		}
	}
	return ts
}

// stop ends the batchers of ts and waits for them. Unless lost, each one first stores what it holds (one
// try) and commits it: this runs inside the revoke callback, while the member still owns the partitions.
func (c *Consumer) stop(ts []topicPartition, lost bool) {
	c.mu.Lock()
	var bs []*batcher
	for _, t := range ts {
		if b := c.batchers[t]; b != nil {
			bs = append(bs, b)
			delete(c.batchers, t)
		}
	}
	c.mu.Unlock()
	for _, b := range bs {
		if lost {
			b.lost.Store(true)
		}
		b.cancel()
	}
	for _, b := range bs {
		<-b.done
	}
}

func (c *Consumer) commit(ctx context.Context, last *kgo.Record) error {
	ctx, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()
	return c.cl.CommitRecords(ctx, last)
}

// batcher is one partition's batch: it takes fetched chunks, decodes them, stores the batch when it is full
// or old enough, and commits the offset of its last record after the sink acknowledged it.
type batcher struct {
	tp     topicPartition
	cfg    *ConsumerConfig
	log    *slog.Logger
	commit func(ctx context.Context, last *kgo.Record) error
	resume func() // fetch this partition again

	cancel        context.CancelFunc
	recs          chan []*kgo.Record
	done          chan struct{}
	lost          atomic.Bool
	highWatermark atomic.Int64

	// the batch (only the run goroutine touches it)
	rows     []Row
	rejected []Rejected
	skipped  int
	last     *kgo.Record
}

func newBatcher(tp topicPartition, cfg *ConsumerConfig, log *slog.Logger, commit func(context.Context, *kgo.Record) error, resume func()) *batcher {
	return &batcher{tp: tp, cfg: cfg, log: log.With("topic", tp.topic, "partition", tp.partition), commit: commit, resume: resume,
		cancel: func() {}, recs: make(chan []*kgo.Record, 1), done: make(chan struct{})}
}

func (b *batcher) size() int { return len(b.rows) + len(b.rejected) + b.skipped }

// run is the batcher's loop; it returns when ctx is done (revoked, lost or shutdown), after final.
func (b *batcher) run(ctx context.Context) {
	defer close(b.done)
	timer := time.NewTimer(time.Hour)
	timer.Stop()
	armed := false
	defer timer.Stop()
	for {
		select {
		case <-ctx.Done():
			b.final()
			return
		case recs := <-b.recs:
			for _, r := range recs {
				b.add(r)
				if b.size() >= b.cfg.MaxRows {
					if !b.flush(ctx) {
						b.final()
						return
					}
					if armed {
						timer.Stop()
						armed = false
					}
				}
			}
			if b.size() > 0 && !armed {
				timer.Reset(b.cfg.FlushInterval)
				armed = true
			}
			b.resume()
		case <-timer.C:
			armed = false
			if !b.flush(ctx) {
				b.final()
				return
			}
		}
	}
}

func (b *batcher) add(kr *kgo.Record) {
	h := make(map[string]string, len(kr.Headers))
	for _, x := range kr.Headers {
		h[x.Key] = string(x.Value)
	}
	row, rej, _ := Decode(kafkax.Record{Topic: kr.Topic, Partition: kr.Partition, Offset: kr.Offset, Key: string(kr.Key), Value: kr.Value,
		Headers: h, Timestamp: kr.Timestamp})
	switch {
	case row != nil:
		b.rows = append(b.rows, *row)
	case rej != nil:
		b.rejected = append(b.rejected, *rej)
		b.log.Warn("record rejected", "offset", kr.Offset, "type", rej.Type, "reason", rej.Reason)
	default:
		b.skipped++
	}
	b.last = kr
}

// flush stores the batch, retrying with back-off until the sink acknowledges it, then commits its last
// offset and empties it. false: ctx ended first; the batch is kept and nothing was committed.
func (b *batcher) flush(ctx context.Context) bool {
	if b.size() == 0 {
		return true
	}
	for try := 0; ; try++ {
		ictx, cancel := context.WithTimeout(ctx, b.cfg.InsertTimeout)
		err := b.store(ictx)
		cancel()
		if err == nil {
			b.committed(ctx)
			return true
		}
		if ctx.Err() != nil {
			return false
		}
		insertErrors.Inc()
		wait := b.cfg.Backoff[min(try, len(b.cfg.Backoff)-1)]
		if try < 3 || (try+1)%8 == 0 { // the first tries, then one line in eight: an outage of hours must not flood the log
			b.log.Warn("insert failed, retrying; offsets not committed", "rows", len(b.rows), "rejected", len(b.rejected),
				"try", try+1, "retry_in", wait.String(), "err", err.Error())
		}
		t := time.NewTimer(wait)
		select {
		case <-ctx.Done():
			t.Stop()
			return false
		case <-t.C:
		}
	}
}

// final runs when the partition is taken away or the service stops: one bounded try to store what is held,
// then its commit. A lost partition and a failed try commit nothing: the records are read again by the next
// owner (or this service's next start) from the last committed offset.
func (b *batcher) final() {
	if b.size() == 0 || b.lost.Load() {
		return
	}
	ctx, cancel := context.WithTimeout(context.Background(), b.cfg.FinalTimeout)
	defer cancel()
	if err := b.store(ctx); err != nil {
		insertErrors.Inc()
		b.log.Warn("final insert failed; offsets not committed, the batch will be read again", "rows", len(b.rows), "err", err.Error())
		return
	}
	b.committed(ctx)
}

func (b *batcher) store(ctx context.Context) error {
	start := time.Now()
	if len(b.rows) > 0 || len(b.rejected) > 0 {
		if err := b.cfg.Sink.Insert(ctx, b.rows, b.rejected); err != nil {
			return err
		}
		batchSeconds.Observe(time.Since(start).Seconds())
	}
	return nil
}

// committed commits the stored batch's last offset and empties the batch. A failed commit is not retried:
// the rows are stored, the next batch's commit covers them, and a restart before that only stores them again.
func (b *batcher) committed(ctx context.Context) {
	rowsInserted.WithLabelValues(b.tp.topic).Add(float64(len(b.rows)))
	rowsRejected.WithLabelValues(b.tp.topic).Add(float64(len(b.rejected)))
	recordsSkipped.WithLabelValues(b.tp.topic).Add(float64(b.skipped))
	last := b.last
	b.rows, b.rejected, b.skipped, b.last = b.rows[:0], b.rejected[:0], 0, nil
	if err := b.commit(context.WithoutCancel(ctx), last); err != nil {
		b.log.Warn("kafka commit failed; the batch is stored and may be stored again", "offset", last.Offset, "err", err.Error())
		return
	}
	p := partitionLabel(b.tp.partition)
	committedOffset.WithLabelValues(b.tp.topic, p).Set(float64(last.Offset + 1))
	if hw := b.highWatermark.Load(); hw > 0 {
		lagRecords.WithLabelValues(b.tp.topic, p).Set(float64(max(hw-(last.Offset+1), 0)))
	}
}
