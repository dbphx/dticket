package kafkax

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"
	"go.opentelemetry.io/otel/trace"
)

func TestParseBrokers(t *testing.T) {
	b, err := ParseBrokers("")
	require.NoError(t, err)
	require.Equal(t, []string{"127.0.0.1:19092"}, b)
	b, err = ParseBrokers(" kafka:9092 ,, k2:9092")
	require.NoError(t, err)
	require.Equal(t, []string{"kafka:9092", "k2:9092"}, b)
	for _, bad := range []string{"kafka", ":9092", "kafka:", ","} {
		_, err := ParseBrokers(bad)
		require.Error(t, err, bad)
	}
}

func TestDLQHeadersRoundTrip(t *testing.T) {
	r := Record{Topic: "dticket.commerce.order.v1", Partition: 4, Offset: 77, Key: "o1", Value: []byte(`{}`),
		Headers: map[string]string{HeaderEventID: "e1", HeaderTraceParent: "tp"}}
	m := dlqMessage(DLQTopic("ticketing"), r, fmt.Errorf("decode: %w", errors.New(strings.Repeat("x", 5000))))
	require.Equal(t, "dticket.dlq.ticketing.v1", m.Topic)
	require.Equal(t, "o1", m.Key)
	require.Equal(t, "dticket.commerce.order.v1", m.Headers[HeaderDLQTopic])
	require.Equal(t, "4", m.Headers[HeaderDLQPartition])
	require.Equal(t, "77", m.Headers[HeaderDLQOffset])
	require.Len(t, m.Headers[HeaderDLQError], maxDLQErrorLen)
	require.True(t, strings.HasPrefix(m.Headers[HeaderDLQError], "*fmt.wrapError>*errors.errorString: decode: xxx"))
	require.Equal(t, "*errors.errorString: bad ?? name?", dlqError(errors.New("bad \u00e9 name\n")),
		"printable ASCII only")
	require.Equal(t, "e1", m.Headers[HeaderEventID])
	require.Len(t, r.Headers, 2, "the consumed record is not modified")

	back, err := replayMessage(fromKgo(toKgo(m)))
	require.NoError(t, err)
	require.Equal(t, Message{Topic: r.Topic, Key: "o1", Value: []byte(`{}`), Headers: r.Headers}, back)

	_, err = replayMessage(Record{Topic: "x", Headers: map[string]string{}})
	require.Error(t, err)
}

func TestToKgoSortsHeaders(t *testing.T) {
	kr := toKgo(Message{Topic: "t", Headers: map[string]string{"b": "2", "a": "1", "c": "3"}})
	require.Nil(t, kr.Key, "no key: the producer spreads keyless records")
	var keys []string
	for _, h := range kr.Headers {
		keys = append(keys, h.Key)
	}
	require.Equal(t, []string{"a", "b", "c"}, keys)
}

func TestInjectTraceKeepsStored(t *testing.T) {
	tid, _ := trace.TraceIDFromHex("4bf92f3577b34da6a3ce929d0e0e4736")
	sid, _ := trace.SpanIDFromHex("00f067aa0ba902b7")
	ctx := trace.ContextWithSpanContext(context.Background(), trace.NewSpanContext(trace.SpanContextConfig{
		TraceID: tid, SpanID: sid, TraceFlags: trace.FlagsSampled}))
	h := map[string]string{}
	InjectTrace(ctx, h)
	require.Equal(t, "00-4bf92f3577b34da6a3ce929d0e0e4736-00f067aa0ba902b7-01", h[HeaderTraceParent])
	h = map[string]string{HeaderTraceParent: "stored"}
	InjectTrace(ctx, h)
	require.Equal(t, "stored", h[HeaderTraceParent])
	h = map[string]string{}
	InjectTrace(context.Background(), h)
	require.Empty(t, h, "no span, no header")
}

func TestTopicsTable(t *testing.T) {
	seen := map[string]bool{}
	for _, tp := range Topics {
		require.False(t, seen[tp.Name], "duplicate %s", tp.Name)
		seen[tp.Name] = true
		require.True(t, strings.HasPrefix(tp.Name, "dticket.") && strings.HasSuffix(tp.Name, ".v1"), tp.Name)
		require.Positive(t, tp.PartitionsDev, tp.Name)
		require.GreaterOrEqual(t, tp.PartitionsProd, tp.PartitionsDev, tp.Name)
		require.Contains(t, []string{"delete", "compact"}, tp.Config["cleanup.policy"], tp.Name)
	}
	require.Len(t, Topics, 12+len(DLQGroups))
	require.True(t, seen[AuditTopic])
	for _, g := range DLQGroups {
		require.True(t, seen[DLQTopic(g)], g)
	}
	p, rf, cfg := Topics[0].layout("development")
	require.Equal(t, int32(6), p)
	require.Equal(t, int16(1), rf)
	require.NotContains(t, cfg, "min.insync.replicas")
	p, rf, cfg = Topics[0].layout("production")
	require.Equal(t, int32(12), p)
	require.Equal(t, int16(3), rf)
	require.Equal(t, "2", cfg["min.insync.replicas"])
	require.NotContains(t, Topics[0].Config, "min.insync.replicas", "layout copies the shared config")
}

func TestNewConsumerValidates(t *testing.T) {
	h := func(context.Context, Record) error { return nil }
	ok := ConsumerConfig{Brokers: []string{"k:9092"}, Group: "g", Topics: []string{"t"}, DLQ: true, Handle: h}
	_, err := NewConsumer(ok)
	require.NoError(t, err)
	for name, mut := range map[string]func(*ConsumerConfig){
		"no brokers":     func(c *ConsumerConfig) { c.Brokers = nil },
		"no group":       func(c *ConsumerConfig) { c.Group = "" },
		"no topics":      func(c *ConsumerConfig) { c.Topics = nil },
		"no handler":     func(c *ConsumerConfig) { c.Handle = nil },
		"neither mode":   func(c *ConsumerConfig) { c.DLQ = false },
		"both modes":     func(c *ConsumerConfig) { c.Blocking = true },
		"short backoffs": func(c *ConsumerConfig) { c.Backoff = DefaultBackoff[:2] },
	} {
		c := ok
		mut(&c)
		_, err := NewConsumer(c)
		require.Error(t, err, name)
	}
}

func TestOutboxHeaderAllowed(t *testing.T) {
	require.Equal(t, "dt-vertical", HeaderVertical)
	require.Equal(t, "dt-idempotency-key", HeaderIdempotencyKey)
	for _, ok := range []string{"dt-vertical", "dt-idempotency-key"} {
		require.True(t, OutboxHeaderAllowed(ok), ok)
	}
	for _, no := range []string{"dt-event-id", "traceparent", "x", "", "DT-Vertical"} {
		require.False(t, OutboxHeaderAllowed(no), no)
	}
}

func TestTopicsHaveFulfilment(t *testing.T) {
	var found *Topic
	byName := map[string]bool{}
	for i, tp := range Topics {
		byName[tp.Name] = true
		if tp.Name == "dticket.commerce.fulfilment.v1" {
			found = &Topics[i]
		}
	}
	require.NotNil(t, found)
	require.Equal(t, int32(3), found.PartitionsDev)
	require.Equal(t, int32(6), found.PartitionsProd)
	require.Equal(t, "delete", found.Config["cleanup.policy"])
	require.Equal(t, "604800000", found.Config["retention.ms"])
	require.Contains(t, DLQGroups, "commerce.saga-replies")
	require.True(t, byName[DLQTopic("commerce.saga-replies")])
	require.Equal(t, "dticket.dlq.commerce.saga-replies.v1", DLQTopic("commerce.saga-replies"))
}
