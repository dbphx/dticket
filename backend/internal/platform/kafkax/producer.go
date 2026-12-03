package kafkax

import (
	"context"
	"errors"
	"log/slog"
	"time"

	"github.com/twmb/franz-go/pkg/kerr"
	"github.com/twmb/franz-go/pkg/kgo"
)

// DeliveryTimeout bounds one record's delivery (retries included) in PublishSync.
const DeliveryTimeout = 30 * time.Second

// ProducerConfig configures NewProducer.
type ProducerConfig struct {
	Brokers  []string
	ClientID string
	Log      *slog.Logger
	Security Security // zero = plaintext
}

// Producer publishes records synchronously with the idempotent producer (acks=all, producer ids and
// sequence numbers: a retried batch is never written twice by the broker; per-partition order is kept
// across retries). Keyed records go to murmur2(key) % partitions, like the Java client, so every record of
// one aggregate lands on one partition.
type Producer struct {
	cl  *kgo.Client
	log *slog.Logger
}

// NewProducer creates the client. It does not connect: a broker that is down fails PublishSync, not this.
func NewProducer(c ProducerConfig) (*Producer, error) {
	if len(c.Brokers) == 0 {
		return nil, errors.New("kafkax: producer needs brokers")
	}
	log := c.Log
	if log == nil {
		log = slog.Default()
	}
	opts := []kgo.Opt{
		kgo.SeedBrokers(c.Brokers...),
		kgo.RequiredAcks(kgo.AllISRAcks()), // the default, and required by idempotence: kept explicit
		kgo.RecordDeliveryTimeout(DeliveryTimeout),
		kgo.ProducerLinger(0),
		kgo.ProducerBatchCompression(kgo.SnappyCompression(), kgo.NoCompression()),
	}
	if c.ClientID != "" {
		opts = append(opts, kgo.ClientID(c.ClientID))
	}
	sec, err := c.Security.Opts()
	if err != nil {
		return nil, err
	}
	opts = append(opts, sec...)
	cl, err := kgo.NewClient(opts...)
	if err != nil {
		return nil, err
	}
	return &Producer{cl: cl, log: log}, nil
}

// PublishSync produces msgs and waits until every one is acknowledged by all in-sync replicas; the error is
// the first failure (then some records may be written: the caller republishes all, and consumers dedupe on
// dt-event-id). The trace context of ctx is added to each record unless it already has a traceparent.
func (p *Producer) PublishSync(ctx context.Context, msgs []Message) error {
	for _, err := range p.PublishEach(ctx, msgs) {
		if err != nil {
			return err
		}
	}
	return nil
}

// PublishEach is PublishSync with one result per message (nil = acknowledged), in msgs order, so that a
// caller can tell a record the broker will never take (IsPermanent) from a batch that failed as a whole.
func (p *Producer) PublishEach(ctx context.Context, msgs []Message) []error {
	errs := make([]error, len(msgs))
	if len(msgs) == 0 {
		return errs
	}
	recs := make([]*kgo.Record, 0, len(msgs))
	idx := make([]int, 0, len(msgs))
	for i, m := range msgs {
		if m.Topic == "" {
			errs[i] = errors.New("kafkax: message without topic")
			continue
		}
		h := make(map[string]string, len(m.Headers)+2)
		for k, v := range m.Headers {
			h[k] = v
		}
		InjectTrace(ctx, h)
		m.Headers = h
		recs = append(recs, toKgo(m))
		idx = append(idx, i)
	}
	if len(recs) == 0 {
		return errs
	}
	res := p.cl.ProduceSync(ctx, recs...)
	byRec := make(map[*kgo.Record]error, len(res))
	for _, r := range res {
		byRec[r.Record] = r.Err
	}
	for j, r := range recs {
		errs[idx[j]] = byRec[r]
	}
	return errs
}

// IsPermanent reports a per-record produce error that retrying cannot fix: the record is too large
// (client-side check against the 1 000 012-byte batch limit, or the broker's), invalid, or its topic is
// unknown to the broker as a name or not authorized. Everything else (timeouts, leader moves, an unknown
// partition while a topic is being created, a broker that is down) is retried.
func IsPermanent(err error) bool {
	for _, e := range []error{kerr.MessageTooLarge, kerr.RecordListTooLarge, kerr.InvalidRecord,
		kerr.InvalidTopicException, kerr.TopicAuthorizationFailed} {
		if errors.Is(err, e) {
			return true
		}
	}
	return false
}

// Ping checks that a broker answers (readiness of later tasks).
func (p *Producer) Ping(ctx context.Context) error { return p.cl.Ping(ctx) }

// Close flushes nothing (PublishSync is synchronous) and closes the connections.
func (p *Producer) Close() { p.cl.Close() }
