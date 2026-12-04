package eventlog

import (
	"context"
	"errors"
	"log/slog"
	"sync"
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

	// One batch per member, across all its partitions: it is stored with ONE insert when it holds MaxRows
	// records or MaxBytes of them, or FlushInterval after its first record, whichever comes first
	// (0 = 20 000, 32 MiB, 1 s). ClickHouse wants few, large inserts: about one a second per member.
	// MaxRows and MaxBytes also bound the member's memory while ClickHouse is down: nothing is polled
	// while a batch waits to be stored.
	MaxRows       int
	MaxBytes      int
	FlushInterval time.Duration
	// Backoff are the waits after a failed insert; the last one repeats until the insert succeeds
	// (nil = 200 ms, 1 s, 5 s, 15 s).
	Backoff []time.Duration
	// InsertTimeout bounds one insert (0 = 30 s); FinalTimeout the single insert of partitions that are being
	// revoked or of a shutdown (0 = 5 s).
	InsertTimeout time.Duration
	FinalTimeout  time.Duration
	// IsolateAfter: after this many tries in a row that failed with a row-level error (rowerr.go: the store
	// refused the content of a row), the batch is searched for the refused rows (member.isolate) (0 = 3).
	// IsolateBudget bounds the time of one search (0 = 2 min).
	IsolateAfter  int
	IsolateBudget time.Duration
	// StuckAfter: a member that could not store its batch for this long says so at ERROR, once a minute (0 = 60 s).
	StuckAfter time.Duration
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
		c.MaxRows = 20000
	}
	if c.MaxBytes <= 0 {
		c.MaxBytes = 32 << 20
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
	if c.IsolateAfter <= 0 {
		c.IsolateAfter = 3
	}
	if c.IsolateBudget <= 0 {
		c.IsolateBudget = 2 * time.Minute
	}
	if c.StuckAfter <= 0 {
		c.StuckAfter = time.Minute
	}
	if c.Log == nil {
		c.Log = slog.Default()
	}
}

// Consumer is one member of the group: the Kafka client and its member batch (member). The poll loop is the
// only goroutine that adds records and the one that stores the batch; while it stores (or waits to retry) it
// does not poll, so a store that is down holds back this member only, with Kafka's retention as the buffer.
// Delivery is at-least-once: a crash or a rebalance between the insert and the commit stores records again,
// and the tables collapse them.
type Consumer struct {
	cfg ConsumerConfig
	log *slog.Logger
	m   *member

	mu  sync.Mutex
	cl  *kgo.Client
	ran bool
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
	cons := &Consumer{cfg: c, log: c.Log.With("group", c.Group)}
	cons.m = newMember(&cons.cfg, cons.log, cons.commit)
	return cons, nil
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

// Run joins the group and consumes until ctx is done; then what the member holds is stored (one try) and
// committed, and the member leaves the group. A Consumer runs once.
func (c *Consumer) Run(ctx context.Context) error {
	c.mu.Lock()
	if c.ran {
		c.mu.Unlock()
		return errors.New("eventlog: consumer already ran")
	}
	c.ran = true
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
		// ownership cannot change between a poll and the moment its records are in the member batch: a polled
		// record is always added under the ownership it was fetched under
		kgo.BlockRebalanceOnPoll(),
		kgo.OnPartitionsAssigned(func(_ context.Context, _ *kgo.Client, ps map[string][]int32) { c.m.assign(flatten(ps)) }),
		kgo.OnPartitionsRevoked(func(_ context.Context, _ *kgo.Client, ps map[string][]int32) { c.m.revoke(flatten(ps)) }),
		kgo.OnPartitionsLost(func(_ context.Context, _ *kgo.Client, ps map[string][]int32) { c.m.lose(flatten(ps)) }),
		kgo.FetchMaxWait(500*time.Millisecond),
		// what the client may hold fetched and not yet polled while a batch waits for the store
		kgo.FetchMaxBytes(16<<20),
		kgo.FetchMaxPartitionBytes(1<<20),
	)...)
	if err != nil {
		return err
	}
	c.mu.Lock()
	c.cl = cl
	c.mu.Unlock()
	defer func() {
		c.m.final() // one try to store and commit what is held
		cl.Close()  // leaves the group
	}()
	c.log.Info("eventlog consumer running", "topics", len(c.cfg.Topics), "max_rows", c.cfg.MaxRows, "max_bytes", c.cfg.MaxBytes,
		"flush", c.cfg.FlushInterval.String())

	for {
		// wait for records no longer than the batch may still age, and take no more than it has room for
		pctx, cancel := ctx, context.CancelFunc(func() {})
		if due, ok := c.m.due(); ok {
			pctx, cancel = context.WithDeadline(ctx, due)
		}
		fetches := cl.PollRecords(pctx, c.m.room())
		cancel()
		if ctx.Err() != nil || fetches.IsClientClosed() {
			cl.AllowRebalance()
			return nil
		}
		fetches.EachError(func(t string, p int32, err error) {
			if !errors.Is(err, context.Canceled) && !errors.Is(err, context.DeadlineExceeded) {
				c.log.Warn("kafka fetch", "topic", t, "partition", p, "err", err)
			}
		})
		fetches.EachPartition(func(p kgo.FetchTopicPartition) {
			if len(p.Records) > 0 {
				c.m.add(topicPartition{p.Topic, p.Partition}, p.Records, p.HighWatermark)
			}
		})
		cl.AllowRebalance() // nothing above waits, so a rebalance is held back only for this loop
		if c.m.ready(time.Now()) {
			if !c.m.flush(ctx) {
				return nil // ctx ended: the deferred final has one more try
			}
		}
	}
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

func (c *Consumer) commit(ctx context.Context, last []*kgo.Record) error {
	ctx, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()
	return c.cl.CommitRecords(ctx, last...)
}
