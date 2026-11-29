package kafkax

import (
	"context"
	"errors"
	"log/slog"
	"time"

	"github.com/twmb/franz-go/pkg/kgo"
)

// DeliveryTimeout bounds one record's delivery (retries included) in PublishSync.
const DeliveryTimeout = 30 * time.Second

// ProducerConfig configures NewProducer.
type ProducerConfig struct {
	Brokers  []string
	ClientID string
	Log      *slog.Logger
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
	if len(msgs) == 0 {
		return nil
	}
	recs := make([]*kgo.Record, len(msgs))
	for i, m := range msgs {
		if m.Topic == "" {
			return errors.New("kafkax: message without topic")
		}
		h := make(map[string]string, len(m.Headers)+2)
		for k, v := range m.Headers {
			h[k] = v
		}
		InjectTrace(ctx, h)
		m.Headers = h
		recs[i] = toKgo(m)
	}
	return p.cl.ProduceSync(ctx, recs...).FirstErr()
}

// Ping checks that a broker answers (readiness of later tasks).
func (p *Producer) Ping(ctx context.Context) error { return p.cl.Ping(ctx) }

// Close flushes nothing (PublishSync is synchronous) and closes the connections.
func (p *Producer) Close() { p.cl.Close() }
