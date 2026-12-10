// Package kafkax is the Kafka layer of the dticket services (plan services-split, Global Constraints
// "Kafka topics", "Consumer groups", "Event envelope"): an idempotent synchronous producer, a consumer group
// runner that commits offsets only after the handler's effect, the topic table and its idempotent bootstrap,
// and the inbox dedupe helper. franz-go (pure Go) underneath.
package kafkax

import (
	"context"
	"errors"
	"fmt"
	"net"
	"sort"
	"strings"
	"time"

	"github.com/twmb/franz-go/pkg/kgo"
	"go.opentelemetry.io/otel/propagation"

	"github.com/dticket/backend/internal/platform/tracing"
)

// Envelope headers of every event record (the outbox relay sets them; Event envelope in the plan).
const (
	HeaderEventID    = "dt-event-id"    // outbox id (UUIDv7): the consumers' dedupe key
	HeaderEventType  = "dt-event-type"  // outbox type, e.g. order.paid
	HeaderAggregate  = "dt-aggregate"   // outbox aggregate
	HeaderSchema     = "dt-schema"      // proto full name of the value
	HeaderOccurredAt = "dt-occurred-at" // RFC 3339 ms
	// HeaderSeq is the outbox seq of the record (decimal). Per key it grows in commit order (the outbox
	// insert follows the key's row lock), so a consumer keeping state per key applies a record only when its
	// seq is above the one it applied last: a DLQ replay or a duplicate never moves the state back.
	HeaderSeq = "dt-seq"
	// HeaderSeqSrc is the outbox schema of the record ("public", "commerce", …): dt-seq values compare only
	// within one source (each schema has its own outbox_seq).
	HeaderSeqSrc      = "dt-seq-src"
	HeaderTraceParent = "traceparent"
	HeaderTraceState  = "tracestate"
)

// Headers a producer sets through outbox.AddWith (the outbox.headers column); the relay copies only these.
const (
	// HeaderVertical is the vertical of the order an event belongs to (e.g. "merch").
	HeaderVertical = "dt-vertical"
	// HeaderIdempotencyKey correlates a saga command with its reply: <sagaId>:<step>:<action>.
	HeaderIdempotencyKey = "dt-idempotency-key"
)

// OutboxHeaderAllowed reports whether name may be carried by outbox.headers: exactly HeaderVertical and
// HeaderIdempotencyKey. Anything else (the fixed envelope headers included) is refused on write and ignored
// by the relay, so a column can never override dt-event-id, dt-seq, traceparent …
func OutboxHeaderAllowed(name string) bool {
	return name == HeaderVertical || name == HeaderIdempotencyKey
}

// Headers the consumer adds to a record it moves to its group's DLQ topic.
const (
	HeaderDLQTopic     = "dt-dlq-topic"
	HeaderDLQPartition = "dt-dlq-partition"
	HeaderDLQOffset    = "dt-dlq-offset"
	HeaderDLQError     = "dt-dlq-error"
)

// maxDLQErrorLen caps dt-dlq-error (a header, not a log).
const maxDLQErrorLen = 256

// Message is one record to publish.
type Message struct {
	Topic   string
	Key     string
	Value   []byte
	Headers map[string]string
}

// Record is one consumed record.
type Record struct {
	Topic     string
	Partition int32
	Offset    int64
	Key       string
	Value     []byte
	Headers   map[string]string
	Timestamp time.Time
}

// EventID is the dt-event-id header ("" when absent).
func (r Record) EventID() string { return r.Headers[HeaderEventID] }

// EventType is the dt-event-type header ("" when absent).
func (r Record) EventType() string { return r.Headers[HeaderEventType] }

// ErrPermanent marks a handler error that retrying cannot fix (undecodable payload, unknown schema): the
// consumer skips the retries and moves the record to the DLQ, or blocks the partition in a blocking group.
// Wrap it: fmt.Errorf("decode %s: %w", typ, kafkax.ErrPermanent).
var ErrPermanent = errors.New("kafkax: permanent failure")

// InjectTrace writes the trace context of ctx (traceparent, tracestate, baggage) into h with the
// between-services propagator. Headers already present win: the relay passes the traceparent stored with
// the outbox row, which is the one of the business transaction, not the relay's.
func InjectTrace(ctx context.Context, h map[string]string) {
	c := propagation.MapCarrier{}
	tracing.Propagator().Inject(ctx, c)
	for k, v := range c {
		if _, ok := h[k]; !ok {
			h[k] = v
		}
	}
}

// ExtractTrace returns ctx carrying the remote span context of r's headers (the handler's spans become
// children of the producer's trace).
func ExtractTrace(ctx context.Context, r Record) context.Context {
	return tracing.Propagator().Extract(ctx, propagation.MapCarrier(r.Headers))
}

// toKgo converts m (headers in sorted order, so a record's bytes do not depend on map order).
func toKgo(m Message) *kgo.Record {
	r := &kgo.Record{Topic: m.Topic, Value: m.Value}
	if m.Key != "" {
		r.Key = []byte(m.Key)
	}
	keys := make([]string, 0, len(m.Headers))
	for k := range m.Headers {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	for _, k := range keys {
		r.Headers = append(r.Headers, kgo.RecordHeader{Key: k, Value: []byte(m.Headers[k])})
	}
	return r
}

// fromKgo converts a fetched record (a repeated header keeps its last value).
func fromKgo(r *kgo.Record) Record {
	h := make(map[string]string, len(r.Headers))
	for _, x := range r.Headers {
		h[x.Key] = string(x.Value)
	}
	return Record{Topic: r.Topic, Partition: r.Partition, Offset: r.Offset, Key: string(r.Key), Value: r.Value,
		Headers: h, Timestamp: r.Timestamp}
}

// dlqMessage is r as it is written to topic: the original key, value and headers, plus the dt-dlq-* headers.
func dlqMessage(topic string, r Record, cause error) Message {
	h := make(map[string]string, len(r.Headers)+4)
	for k, v := range r.Headers {
		h[k] = v
	}
	msg := dlqError(cause)
	h[HeaderDLQTopic] = r.Topic
	h[HeaderDLQPartition] = fmt.Sprint(r.Partition)
	h[HeaderDLQOffset] = fmt.Sprint(r.Offset)
	h[HeaderDLQError] = msg
	return Message{Topic: topic, Key: r.Key, Value: r.Value, Headers: h}
}

// dlqError is the dt-dlq-error value: the chain of error types, then the message reduced to printable ASCII,
// at most maxDLQErrorLen bytes in all ("*fmt.wrapError>*errors.errorString: decode: boom"). DLQ records are
// kept 30 days and read by operators: handler errors must not carry PII (names, e-mails, phones, tokens);
// name ids instead.
func dlqError(err error) string {
	var types []string
	for e := err; e != nil && len(types) < 8; e = errors.Unwrap(e) {
		types = append(types, fmt.Sprintf("%T", e))
	}
	b := []byte(strings.Join(types, ">") + ": " + err.Error())
	for i, c := range b {
		if c < 0x20 || c > 0x7e {
			b[i] = '?'
		}
	}
	if len(b) > maxDLQErrorLen {
		b = b[:maxDLQErrorLen]
	}
	return string(b)
}

// replayMessage is the original record of a DLQ record r: back to dt-dlq-topic, without the dt-dlq-* headers.
func replayMessage(r Record) (Message, error) {
	topic := r.Headers[HeaderDLQTopic]
	if topic == "" {
		return Message{}, fmt.Errorf("%s/%d@%d has no %s header", r.Topic, r.Partition, r.Offset, HeaderDLQTopic)
	}
	h := make(map[string]string, len(r.Headers))
	for k, v := range r.Headers {
		if !strings.HasPrefix(k, "dt-dlq-") {
			h[k] = v
		}
	}
	return Message{Topic: topic, Key: r.Key, Value: r.Value, Headers: h}, nil
}

// ParseBrokers parses a KAFKA_BROKERS comma list of host:port ("" → 127.0.0.1:19092, the compose EXTERNAL
// listener for host processes).
func ParseBrokers(s string) ([]string, error) {
	if strings.TrimSpace(s) == "" {
		return []string{"127.0.0.1:19092"}, nil
	}
	var out []string
	for _, b := range strings.Split(s, ",") {
		b = strings.TrimSpace(b)
		if b == "" {
			continue
		}
		if h, p, err := net.SplitHostPort(b); err != nil || h == "" || p == "" {
			return nil, fmt.Errorf("%q is not host:port", b)
		}
		out = append(out, b)
	}
	if len(out) == 0 {
		return nil, errors.New("no broker")
	}
	return out, nil
}
