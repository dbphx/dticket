// Package auditlog is the producer of the audit records of the event log (topic dticket.log.audit.v1;
// docs/superpowers/specs/2026-12-04-eventlog-clickhouse-design.md, "Producer library"): one record per HTTP
// request of the routes that matter (http), per call to or callback from a payment gateway (gateway), per
// refusal or flag that signals abuse (limit).
//
// It is never on the path of what it describes:
//
//   - Emit only puts a pointer on a bounded in-memory queue (default 10 000). It never blocks, never returns
//     an error and never panics into its caller. A full queue drops the record;
//   - one background goroutine per process turns the queued records into masked JSON (encode.go) and hands
//     them to a Kafka client of its own (acks=1, linger 200 ms, lz4), with TryProduce: a client whose buffer
//     is full drops the record. The client is not shared with the outbox relay or any consumer;
//   - Kafka down or slow: records wait in the client (bounded, at most the queue size) for DeliveryTimeout,
//     then are dropped. Every drop is counted in dticket_auditlog_dropped_total{reason} and reported by one
//     WARN a minute;
//   - memory is bounded by bytes as well as by records: the queue and the client's buffer each hold at most
//     MaxBufferBytes (32 MiB by default);
//   - limit records are capped per rule and outcome (LimitPerRule a second, 50 by default; a fifth of it for
//     PASS / OK): a flood of one kind cannot fill the queue the order and payment records share, nor crowd
//     out another outcome of the same rule;
//   - AUDITLOG_ENABLED=false: Start returns a Logger whose Emit does nothing;
//   - Close flushes for at most 2 s.
//
// The records are lossy by design. What must not be lost goes through the outbox.
package auditlog

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"os"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/twmb/franz-go/pkg/kgo"

	"github.com/dticket/backend/internal/platform/kafkax"
)

// Topic is the audit topic.
const Topic = kafkax.AuditTopic

// Kind is the kind of a record (the source of its row in the event log).
type Kind string

const (
	KindHTTP    Kind = "http"
	KindGateway Kind = "gateway"
	KindLimit   Kind = "limit"
)

// Defaults of Config.
const (
	DefaultQueueSize     = 10_000
	DefaultLinger        = 200 * time.Millisecond
	DefaultShutdownFlush = 2 * time.Second
	// DeliveryTimeout is how long the Kafka client keeps a record it cannot deliver before dropping it.
	DeliveryTimeout = 15 * time.Second
	// MaxBody caps each parameter map of a record (request, response, attrs), as JSON.
	MaxBody = 4 << 10
	// MaxRecord caps a whole record, as JSON: a larger one is dropped (too_large).
	MaxRecord = 24 << 10
	// MaxUserAgent caps the user agent (characters).
	MaxUserAgent = 256
	// DefaultMaxBufferBytes bounds the records waiting to be encoded (their size in memory, estimated) and,
	// separately, the encoded records the Kafka client holds.
	DefaultMaxBufferBytes = 32 << 20
	// DefaultLimitPerRule is how many limit records of one rule are taken a second (and the burst).
	DefaultLimitPerRule = 50
)

// Record is one audit record as its caller knows it. A field left empty is filled from the request of ctx
// when Emit runs inside a request that went through Middleware (request id, customer id, the ids set with
// With, client IP, device hash). Maps must not be changed after Emit.
type Record struct {
	Kind Kind
	// At is when it happened (zero: when Emit was called).
	At time.Time

	RequestID, CustomerID, OrderID, AttemptID, AdmissionJTI, QueueID, EventID, ShowID string
	IP, DeviceHash                                                                    string
	// Status: the HTTP status, a gateway outcome, or REFUSED / FLAGGED / PASS / FAIL for a limit record.
	Status    string
	ErrorCode string
	Duration  time.Duration

	// http
	Method, Route, UserAgent string
	// IdempotencyKey is the raw header: only its salted hash leaves the process.
	IdempotencyKey string
	// Subject is the e-mail address or phone number the request is about: only its salted hash leaves the
	// process.
	Subject string

	// gateway
	Provider, Operation, ProviderRef, ProviderTxnID, ResultCode string
	SignatureValid                                              *bool
	// Request and Response are the parameters sent and received. Secrets and signatures are removed by the
	// encoder (platform/pii), whatever the caller passes.
	Request, Response map[string]string

	// limit
	Rule  string
	Attrs map[string]string

	// errBody is the start of an error response of an http record: the encoder reads the error code from it.
	errBody []byte
	// size is the record's estimated size in memory while it is queued.
	size int64
}

// approxSize estimates what r holds in memory: the struct, its strings and its maps.
func approxSize(r *Record) int64 {
	n := 512 + len(r.RequestID) + len(r.CustomerID) + len(r.OrderID) + len(r.AttemptID) + len(r.AdmissionJTI) + len(r.QueueID) +
		len(r.EventID) + len(r.ShowID) + len(r.IP) + len(r.DeviceHash) + len(r.Status) + len(r.ErrorCode) + len(r.Method) + len(r.Route) +
		len(r.UserAgent) + len(r.IdempotencyKey) + len(r.Subject) + len(r.Provider) + len(r.Operation) + len(r.ProviderRef) +
		len(r.ProviderTxnID) + len(r.ResultCode) + len(r.Rule) + cap(r.errBody)
	for _, m := range []map[string]string{r.Request, r.Response, r.Attrs} {
		for k, v := range m {
			n += 48 + len(k) + len(v)
		}
	}
	return int64(n)
}

// Config configures New.
type Config struct {
	// Enabled false: Emit does nothing and no Kafka client is created.
	Enabled bool
	// Service names the producing service in every record (commerce, queue-http, identity).
	Service string
	// Instance is the host name ("" = os.Hostname).
	Instance string
	Brokers  []string
	Security kafkax.Security
	// Topic "" = Topic.
	Topic string
	// QueueSize bounds the records waiting to be encoded, and again the records waiting in the Kafka client
	// (0 = DefaultQueueSize).
	QueueSize int
	// MaxBufferBytes bounds the queue by the estimated size of its records, and again the encoded bytes the
	// Kafka client holds (0 = DefaultMaxBufferBytes): at most twice this in all.
	MaxBufferBytes int
	// LimitPerRule caps the limit records of one rule and outcome a second (0 = DefaultLimitPerRule; negative
	// = no cap); PASS / OK outcomes get a fifth of it.
	LimitPerRule int
	Linger       time.Duration
	// HashSalt salts the hashes of e-mail addresses, phone numbers and idempotency keys (AUDITLOG_HASH_SALT).
	HashSalt string
	// ShutdownFlush bounds Close (0 = DefaultShutdownFlush).
	ShutdownFlush time.Duration
	Log           *slog.Logger

	// Sink, when set, replaces the Kafka client: every encoded record is handed to it, in the flusher's
	// goroutine (tests: auditlogtest.Capture).
	Sink func(*kgo.Record)

	// produce replaces the Kafka client (this package's tests).
	produce producer
}

// sinkProducer hands the records to a function.
type sinkProducer struct{ f func(*kgo.Record) }

func (p sinkProducer) TryProduce(r *kgo.Record, done func(error)) { p.f(r); done(nil) }
func (p sinkProducer) Flush(context.Context) error                { return nil }
func (p sinkProducer) Close()                                     {}

// FromEnv reads AUDITLOG_ENABLED (default true outside production; in production it must be set to turn the
// log on), AUDITLOG_HASH_SALT (required in production when enabled), AUDITLOG_QUEUE_SIZE,
// AUDITLOG_MAX_BUFFER_BYTES and AUDITLOG_KAFKA_BROKERS (default: brokers, the service's own). prod is kafkax.IsProd(APP_ENV / NODE_ENV).
func FromEnv(get func(string) string, service string, brokers []string, sec kafkax.Security, prod bool, log *slog.Logger) (Config, error) {
	c := Config{Service: service, Brokers: brokers, Security: sec, Log: log, Enabled: !prod, HashSalt: get("AUDITLOG_HASH_SALT")}
	if v := strings.TrimSpace(get("AUDITLOG_ENABLED")); v != "" {
		b, err := strconv.ParseBool(v)
		if err != nil {
			return c, fmt.Errorf("AUDITLOG_ENABLED %q: want true or false", v)
		}
		c.Enabled = b
	}
	if v := strings.TrimSpace(get("AUDITLOG_QUEUE_SIZE")); v != "" {
		n, err := strconv.Atoi(v)
		if err != nil || n < 1 || n > 1_000_000 {
			return c, fmt.Errorf("AUDITLOG_QUEUE_SIZE %q: want 1 to 1000000", v)
		}
		c.QueueSize = n
	}
	if v := strings.TrimSpace(get("AUDITLOG_MAX_BUFFER_BYTES")); v != "" {
		n, err := strconv.Atoi(v)
		if err != nil || n < 1<<20 || n > 1<<30 {
			return c, fmt.Errorf("AUDITLOG_MAX_BUFFER_BYTES %q: want 1048576 to 1073741824", v)
		}
		c.MaxBufferBytes = n
	}
	if v := strings.TrimSpace(get("AUDITLOG_KAFKA_BROKERS")); v != "" {
		b, err := kafkax.ParseBrokers(v)
		if err != nil {
			return c, fmt.Errorf("AUDITLOG_KAFKA_BROKERS: %w", err)
		}
		c.Brokers = b
	}
	if c.Enabled && prod && len(c.HashSalt) < 16 {
		return c, errors.New("AUDITLOG_HASH_SALT: at least 16 characters are required in production when AUDITLOG_ENABLED=true")
	}
	return c, nil
}

// producer is the Kafka client as the logger uses it.
type producer interface {
	// TryProduce never blocks: done is called once, later, with nil when the broker acknowledged the record.
	TryProduce(r *kgo.Record, done func(error))
	Flush(ctx context.Context) error
	Close()
}

type kgoProducer struct{ cl *kgo.Client }

func (p kgoProducer) TryProduce(r *kgo.Record, done func(error)) {
	p.cl.TryProduce(context.Background(), r, func(_ *kgo.Record, err error) { done(err) })
}
func (p kgoProducer) Flush(ctx context.Context) error { return p.cl.Flush(ctx) }
func (p kgoProducer) Close()                          { p.cl.Close() }

// Logger is the audit producer of one process.
type Logger struct {
	cfg      Config
	log      *slog.Logger
	q        chan *Record
	p        producer
	stop     chan struct{}
	done     chan struct{}
	closed   atomic.Bool
	once     sync.Once
	deadline atomic.Int64 // unix nanoseconds of Close's limit (0: not closing)
	salt     []byte

	// drops since the last warning, by reason (the flusher reports them)
	warnMu   sync.Mutex
	pending  map[string]int64
	lastWarn time.Time

	// qBytes is the estimated size of the queued records.
	qBytes atomic.Int64
	// accepted counts the records queued; settled those that ended (acknowledged or dropped). At Close what is
	// accepted and not settled is dropped (shutdown), once: final stops later callbacks from counting again.
	accepted atomic.Int64
	stMu     sync.Mutex
	settled  int64
	lost     int64 // of them, dropped as shutdown
	final    bool
	// the token buckets of the limit records, by rule
	limMu   sync.Mutex
	buckets map[string]*bucket
}

// bucket is a token bucket: rate tokens a second, at most rate held.
type bucket struct {
	tokens float64
	at     time.Time
}

// maxRules bounds the buckets: past it, new rules share one.
const maxRules = 128

// limitKey is the bucket of a limit record: its rule, its outcome and, for the rate limiters, which limit
// (attrs["limit"]: order.get, payment.create, …). All three are constants of the code, so the set is small.
// Outcomes do not share a bucket: a burst of Turnstile passes cannot crowd out the failures, nor the refusals
// of the order poll those of order or payment creation.
func limitKey(r *Record) string {
	return r.Rule + "|" + r.Status + "|" + r.Attrs["limit"]
}

// passDivisor: an outcome that refuses nothing (PASS, OK) gets a fifth of the cap (10 a second by default).
const passDivisor = 5

// allowLimit takes one token of r's bucket; false: that rule and outcome is over its cap this second.
func (l *Logger) allowLimit(r *Record, now time.Time) bool {
	rate := float64(l.cfg.LimitPerRule)
	if rate < 0 {
		return true
	}
	if r.Status == "PASS" || r.Status == "OK" {
		rate = max(1, rate/passDivisor)
	}
	rule := limitKey(r)
	l.limMu.Lock()
	defer l.limMu.Unlock()
	b := l.buckets[rule]
	if b == nil {
		if len(l.buckets) >= maxRules {
			rule = ""
			b = l.buckets[rule]
		}
		if b == nil {
			b = &bucket{tokens: rate, at: now}
			l.buckets[rule] = b
		}
	}
	if d := now.Sub(b.at).Seconds(); d > 0 {
		b.tokens = min(rate, b.tokens+d*rate)
		b.at = now
	}
	if b.tokens < 1 {
		return false
	}
	b.tokens--
	return true
}

// settle ends one accepted record: acknowledged (reason "") or dropped. After Close has counted what was
// left, it does nothing.
func (l *Logger) settle(reason string) {
	l.stMu.Lock()
	if l.final {
		l.stMu.Unlock()
		return
	}
	l.settled++
	if reason == ReasonShutdown {
		l.lost++
	}
	l.stMu.Unlock()
	if reason == "" {
		produced.Add(1)
		return
	}
	l.drop(reason, 1)
}

// New returns the logger of cfg and starts its flusher. It does not connect: a broker that is down drops
// records, it does not fail New. A disabled config gives a logger whose Emit does nothing.
func New(cfg Config) (*Logger, error) {
	if cfg.Log == nil {
		cfg.Log = slog.Default()
	}
	registerMetrics()
	l := &Logger{cfg: cfg, log: cfg.Log.With("component", "auditlog"), pending: map[string]int64{}, buckets: map[string]*bucket{}}
	if !cfg.Enabled {
		return l, nil
	}
	if cfg.Service == "" {
		return nil, errors.New("auditlog: a service name is required")
	}
	if l.cfg.Instance == "" {
		l.cfg.Instance, _ = os.Hostname()
	}
	if l.cfg.Topic == "" {
		l.cfg.Topic = Topic
	}
	if l.cfg.QueueSize <= 0 {
		l.cfg.QueueSize = DefaultQueueSize
	}
	if l.cfg.Linger <= 0 {
		l.cfg.Linger = DefaultLinger
	}
	if l.cfg.ShutdownFlush <= 0 {
		l.cfg.ShutdownFlush = DefaultShutdownFlush
	}
	if l.cfg.MaxBufferBytes <= 0 {
		l.cfg.MaxBufferBytes = DefaultMaxBufferBytes
	}
	if l.cfg.LimitPerRule == 0 {
		l.cfg.LimitPerRule = DefaultLimitPerRule
	}
	salt := cfg.HashSalt
	if salt == "" {
		salt = "dticket-dev-auditlog-salt" // dev only: FromEnv refuses an empty salt in production
	}
	l.salt = []byte(salt)
	l.p = cfg.produce
	if l.p == nil && cfg.Sink != nil {
		l.p = sinkProducer{cfg.Sink}
	}
	if l.p == nil {
		if len(cfg.Brokers) == 0 {
			return nil, errors.New("auditlog: brokers are required")
		}
		sec, err := cfg.Security.Opts()
		if err != nil {
			return nil, err
		}
		cl, err := kgo.NewClient(append(sec,
			kgo.SeedBrokers(cfg.Brokers...),
			kgo.ClientID(cfg.Service+"-auditlog"),
			kgo.DefaultProduceTopic(l.cfg.Topic),
			// acks=1: the leader's write is enough for a lossy log, and it does not wait for the followers.
			// Idempotence needs acks=all, so it is off: a retried batch may be written twice.
			kgo.RequiredAcks(kgo.LeaderAck()),
			kgo.DisableIdempotentWrite(),
			kgo.ProducerLinger(l.cfg.Linger),
			kgo.ProducerBatchCompression(kgo.Lz4Compression(), kgo.NoCompression()),
			// what the client may hold while the broker is slow or down; past it TryProduce fails at once
			kgo.MaxBufferedRecords(l.cfg.QueueSize),
			kgo.MaxBufferedBytes(l.cfg.MaxBufferBytes),
			kgo.RecordDeliveryTimeout(DeliveryTimeout),
			kgo.ProduceRequestTimeout(5*time.Second),
			kgo.DialTimeout(3*time.Second),
			kgo.UnknownTopicRetries(2),
		)...)
		if err != nil {
			return nil, fmt.Errorf("auditlog: kafka client: %w", err)
		}
		l.p = kgoProducer{cl}
	}
	l.q = make(chan *Record, l.cfg.QueueSize)
	l.stop, l.done = make(chan struct{}), make(chan struct{})
	queueLen.Store(l.queueLen)
	go l.run()
	return l, nil
}

func (l *Logger) queueLen() int { return len(l.q) }

// Enabled reports whether Emit does anything.
func (l *Logger) Enabled() bool { return l != nil && l.cfg.Enabled && !l.closed.Load() }

// Emit queues r. It never blocks and never fails: a record that cannot be queued is dropped and counted.
// The fields r leaves empty are filled from the request of ctx (Middleware).
func (l *Logger) Emit(ctx context.Context, r Record) {
	if !l.Enabled() {
		return
	}
	defer func() {
		if rec := recover(); rec != nil {
			l.drop(ReasonPanic, 1)
		}
	}()
	if r.At.IsZero() {
		r.At = time.Now()
	}
	if r.Kind == KindLimit && !l.allowLimit(&r, r.At) {
		l.drop(ReasonLimitCapped, 1)
		return
	}
	fillFromContext(ctx, &r)
	l.enqueue(&r)
}

func (l *Logger) enqueue(r *Record) {
	r.size = approxSize(r)
	if l.qBytes.Load()+r.size > int64(l.cfg.MaxBufferBytes) {
		l.drop(ReasonQueueFull, 1)
		return
	}
	select {
	case l.q <- r:
		l.qBytes.Add(r.size)
		l.accepted.Add(1)
		emitted.Add(1)
	default:
		l.drop(ReasonQueueFull, 1)
	}
}

// Drop reasons (the label of dticket_auditlog_dropped_total).
const (
	ReasonQueueFull = "queue_full" // more records than the flusher encodes: the queue was full (by count or by bytes)
	ReasonKafka     = "kafka"      // the broker did not take the record in time, or the client's buffer was full
	ReasonEncode    = "encode"     // the record could not be encoded
	ReasonTooLarge  = "too_large"  // the record is over MaxRecord
	ReasonShutdown  = "shutdown"   // not delivered within the shutdown flush
	ReasonPanic     = "panic"      // a panic inside the library (recovered)
	// ReasonLimitCapped: a limit record over its rule's cap (LimitPerRule a second)
	ReasonLimitCapped = "limit_capped"
)

var reasons = []string{ReasonQueueFull, ReasonKafka, ReasonEncode, ReasonTooLarge, ReasonShutdown, ReasonPanic, ReasonLimitCapped}

func (l *Logger) drop(reason string, n int64) {
	if n <= 0 {
		return
	}
	if c := dropped[reason]; c != nil {
		c.Add(n)
	}
	l.warnMu.Lock()
	l.pending[reason] += n
	l.warnMu.Unlock()
}

// warn writes the drops since the last warning, at most once a minute (force: now, at shutdown).
func (l *Logger) warn(force bool) {
	l.warnMu.Lock()
	if len(l.pending) == 0 || (!force && time.Since(l.lastWarn) < time.Minute) {
		l.warnMu.Unlock()
		return
	}
	args := make([]any, 0, 2*len(l.pending)+2)
	var total int64
	for _, reason := range reasons {
		if n := l.pending[reason]; n > 0 {
			args = append(args, reason, n)
			total += n
		}
	}
	l.pending = map[string]int64{}
	l.lastWarn = time.Now()
	l.warnMu.Unlock()
	l.log.Warn("audit records dropped", append([]any{"records", total}, args...)...)
}

// run is the flusher: the only goroutine that encodes and produces.
func (l *Logger) run() {
	defer close(l.done)
	t := time.NewTicker(5 * time.Second)
	defer t.Stop()
	for {
		select {
		case r := <-l.q:
			l.qBytes.Add(-r.size)
			l.produce(r)
		case <-t.C:
			l.warn(false)
		case <-l.stop:
			// what is queued, until the shutdown limit
			for {
				select {
				case r := <-l.q:
					l.qBytes.Add(-r.size)
					if time.Now().UnixNano() > l.deadline.Load() {
						l.settle(ReasonShutdown)
						continue
					}
					l.produce(r)
				default:
					return
				}
			}
		}
	}
}

func (l *Logger) produce(r *Record) {
	handed := false
	defer func() {
		if rec := recover(); rec != nil && !handed {
			l.settle(ReasonPanic)
		}
	}()
	key, value, err := l.encode(r)
	if err != nil {
		if errors.Is(err, errTooLarge) {
			l.settle(ReasonTooLarge)
		} else {
			l.settle(ReasonEncode)
		}
		return
	}
	rec := &kgo.Record{Topic: l.cfg.Topic, Value: value, Timestamp: r.At, Headers: []kgo.RecordHeader{
		{Key: kafkax.HeaderEventType, Value: []byte("audit." + string(r.Kind))},
		{Key: kafkax.HeaderOccurredAt, Value: []byte(r.At.UTC().Format(time.RFC3339Nano))},
		{Key: kafkax.HeaderSchema, Value: []byte(Schema)},
	}}
	if key != "" { // no trace key: a nil key, so that such records spread over the partitions
		rec.Key = []byte(key)
	}
	handed = true
	l.p.TryProduce(rec, func(err error) {
		switch {
		case err == nil:
			l.settle("")
		case l.closed.Load():
			l.settle(ReasonShutdown)
		default:
			l.settle(ReasonKafka)
		}
	})
	l.warn(false)
}

// Close stops the logger: Emit does nothing from now on, what is queued is encoded and what the client holds
// is flushed, for at most ShutdownFlush in all; the rest is dropped (shutdown) and counted.
func (l *Logger) Close() {
	if l == nil || !l.cfg.Enabled {
		return
	}
	l.once.Do(func() {
		limit := time.Now().Add(l.cfg.ShutdownFlush)
		l.deadline.Store(limit.UnixNano())
		l.closed.Store(true)
		close(l.stop)
		select {
		case <-l.done:
		case <-time.After(l.cfg.ShutdownFlush):
		}
		ctx, cancel := context.WithDeadline(context.Background(), limit.Add(50*time.Millisecond))
		err := l.p.Flush(ctx)
		cancel()
		if err != nil {
			// the client fails what it still holds when it is closed: each record's callback counts it (shutdown)
			l.log.Warn("audit records not flushed at shutdown", "err", err.Error())
		}
		l.p.Close()
		// What was accepted and has not ended by now (still queued, or in the client without its callback yet)
		// is dropped, counted once: a callback that comes later counts nothing.
		l.stMu.Lock()
		l.final = true
		left := l.accepted.Load() - l.settled
		lost := l.lost + left
		l.stMu.Unlock()
		l.drop(ReasonShutdown, left)
		l.warn(true)
		l.log.Info("audit log closed", "accepted", l.accepted.Load(), "not_delivered_at_shutdown", lost)
	})
}

// ---------- the process logger ----------

var def atomic.Pointer[Logger]

// SetDefault makes l the logger of Emit, Middleware and the helpers (nil: none). It returns the previous one.
func SetDefault(l *Logger) *Logger { return def.Swap(l) }

// Default is the process logger (nil: none, Emit does nothing).
func Default() *Logger { return def.Load() }

// Start builds the logger of cfg and makes it the process logger. The returned function closes it (flushing
// for at most 2 s) and must run when the process stops serving.
func Start(cfg Config) (stop func(), err error) {
	l, err := New(cfg)
	if err != nil {
		return func() {}, err
	}
	SetDefault(l)
	if cfg.Enabled {
		l.log.Info("audit log on", "topic", l.cfg.Topic, "queue", l.cfg.QueueSize, "brokers", strings.Join(cfg.Brokers, ","))
	} else {
		l.log.Info("audit log off (AUDITLOG_ENABLED)")
	}
	return func() {
		def.CompareAndSwap(l, nil)
		l.Close()
	}, nil
}

// Emit queues r on the process logger: never blocks, never fails. Without a logger it does nothing.
func Emit(ctx context.Context, r Record) { Default().Emit(ctx, r) }

// Enabled reports whether the process logger takes records (callers that would build a costly record ask
// first).
func Enabled() bool { return Default().Enabled() }
