// Package apihealth is the producer of the auto-brake's input (spec 06 §6.4, chaos CH-09).
//
// Each api pod records its order-route outcomes and latency in a rolling 60 s window (Recorder) and
// publishes a summary every second (Publisher) into the HASH wr:{qid}:apiHealth, one field per pod:
// {"ts","total","err5xx","p95Ms"}. The controller's Reader pools the live pods into one core.Health
// (api5xxPct over all order requests, holdP95Ms of the worst pod) for core.NextBrake.
//
// A dead api cannot report its own 5xx. So when every pod has been silent for DeadAfter, the Reader
// answers api5xxPct = 100 with a fresh ts (checkout is down), and the brake goes to 0. That is
// deliberately not §6.4's "health.ts older than 30 s → hold": stale data from a working pipeline still
// holds, but a missing heartbeat from the api itself is a measurement, not a gap. A stack where no api
// has ever published (no field ever seen) has no data and holds. After a gap in the controller's reads
// (new leader, Redis outage) the pods get DeadAfter to beat again before silence counts.
package apihealth

import (
	"context"
	"encoding/json"
	"log/slog"
	"math"
	"net/http"
	"strconv"
	"sync"
	"time"

	"github.com/redis/go-redis/v9"

	"github.com/dticket/backend/internal/wr/core"
)

const (
	// Window is the rolling window of the 5xx rate and p95 (§6.4: "api 5xx > 2 % trong 1 phút").
	Window = 60 * time.Second
	// DefaultInterval: each pod publishes this often.
	DefaultInterval = time.Second
	// DefaultDeadAfter: no pod published for this long → the api is down (api5xxPct 100).
	DefaultDeadAfter = 10 * time.Second
	// PruneAfter: the Reader drops a pod's field this long after its last report (scaled down, replaced).
	PruneAfter = 10 * time.Minute
	// hashTTL: the whole hash disappears when no pod publishes any more.
	hashTTL = 30 * time.Minute
)

// ---------- Recorder ----------

// latency histogram bounds (ms); p95 reports the upper bound of its bucket. 500 (the §6.4 threshold) is a
// bound, so "p95 > 500" is exact.
var boundsMs = [...]float64{5, 10, 25, 50, 100, 250, 500, 750, 1_000, 2_500, 5_000, 10_000}

const overflowMs = 30_000

type bucket struct {
	sec           int64
	total, err5xx int64
	hist          [len(boundsMs) + 1]int64
}

// Sample is a pod's summary of the window.
type Sample struct {
	Total, Err5xx int64
	P95Ms         float64
}

// Api5xxPct is the share of 5xx answers in percent (0 without requests).
func (s Sample) Api5xxPct() float64 {
	if s.Total == 0 {
		return 0
	}
	return float64(s.Err5xx) * 100 / float64(s.Total)
}

// Recorder keeps one bucket per second over Window.
type Recorder struct {
	now     func() time.Time
	mu      sync.Mutex
	buckets [int(Window / time.Second)]bucket
}

func NewRecorder(now func() time.Time) *Recorder {
	if now == nil {
		now = time.Now
	}
	return &Recorder{now: now}
}

// Record adds one answer of the order route.
func (r *Recorder) Record(status int, latency time.Duration) {
	sec := r.now().Unix()
	ms := float64(latency) / float64(time.Millisecond)
	i := len(boundsMs)
	for j, b := range boundsMs {
		if ms <= b {
			i = j
			break
		}
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	b := &r.buckets[sec%int64(len(r.buckets))]
	if b.sec != sec {
		*b = bucket{sec: sec}
	}
	b.total++
	if status >= 500 {
		b.err5xx++
	}
	b.hist[i]++
}

// Snapshot sums the buckets of the last Window.
func (r *Recorder) Snapshot() Sample {
	now := r.now().Unix()
	oldest := now - int64(len(r.buckets)) + 1
	var s Sample
	var hist [len(boundsMs) + 1]int64
	r.mu.Lock()
	for _, b := range r.buckets {
		if b.total == 0 || b.sec < oldest || b.sec > now {
			continue
		}
		s.Total += b.total
		s.Err5xx += b.err5xx
		for i, n := range b.hist {
			hist[i] += n
		}
	}
	r.mu.Unlock()
	if s.Total == 0 {
		return Sample{}
	}
	rank := int64(math.Ceil(0.95 * float64(s.Total)))
	var cum int64
	for i, n := range hist {
		cum += n
		if cum >= rank {
			if i < len(boundsMs) {
				s.P95Ms = boundsMs[i]
			} else {
				s.P95Ms = overflowMs
			}
			break
		}
	}
	return s
}

type statusWriter struct {
	http.ResponseWriter
	status int
}

func (w *statusWriter) WriteHeader(code int) {
	if w.status == 0 {
		w.status = code
	}
	w.ResponseWriter.WriteHeader(code)
}

func (w *statusWriter) Write(b []byte) (int, error) {
	if w.status == 0 {
		w.status = http.StatusOK
	}
	return w.ResponseWriter.Write(b)
}

func (w *statusWriter) Unwrap() http.ResponseWriter { return w.ResponseWriter }

// Middleware records every answer of next (a panic counts as 500 and is re-raised for the recoverer).
func (r *Recorder) Middleware(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		start := time.Now()
		sw := &statusWriter{ResponseWriter: w}
		defer func() {
			if rec := recover(); rec != nil {
				r.Record(http.StatusInternalServerError, time.Since(start))
				panic(rec)
			}
			st := sw.status
			if st == 0 {
				st = http.StatusOK
			}
			r.Record(st, time.Since(start))
		}()
		next.ServeHTTP(sw, req)
	})
}

// ---------- Publisher (api pod) ----------

type podReport struct {
	Ts     int64   `json:"ts"`
	Total  int64   `json:"total"`
	Err5xx int64   `json:"err5xx"`
	P95Ms  float64 `json:"p95Ms"`
}

type PublisherOptions struct {
	Redis    redis.Cmdable
	Recorder *Recorder
	// PodID names this pod's field (hostname + pid by default in cmd/api).
	PodID    string
	Qid      string // default "main"
	Interval time.Duration
	Now      func() time.Time
	Log      *slog.Logger
}

type Publisher struct {
	o   PublisherOptions
	key string
}

func NewPublisher(o PublisherOptions) *Publisher {
	if o.Qid == "" {
		o.Qid = "main"
	}
	if o.Interval <= 0 {
		o.Interval = DefaultInterval
	}
	if o.Now == nil {
		o.Now = time.Now
	}
	if o.Log == nil {
		o.Log = slog.New(slog.DiscardHandler)
	}
	return &Publisher{o: o, key: core.NewKeys(o.Qid).ApiHealth}
}

// PublishOnce writes this pod's report and refreshes the hash TTL.
func (p *Publisher) PublishOnce(ctx context.Context) error {
	s := p.o.Recorder.Snapshot()
	b, _ := json.Marshal(podReport{Ts: p.o.Now().UnixMilli(), Total: s.Total, Err5xx: s.Err5xx, P95Ms: s.P95Ms})
	pipe := p.o.Redis.Pipeline()
	pipe.HSet(ctx, p.key, p.o.PodID, string(b))
	pipe.PExpire(ctx, p.key, hashTTL)
	_, err := pipe.Exec(ctx)
	return err
}

// Run publishes every Interval until ctx is done. A failed publish is logged (at most once per minute)
// and retried on the next beat: a Redis outage looks like a silent api only if it outlasts DeadAfter.
func (p *Publisher) Run(ctx context.Context) {
	t := time.NewTicker(p.o.Interval)
	defer t.Stop()
	var lastLog time.Time
	for {
		cctx, cancel := context.WithTimeout(ctx, p.o.Interval)
		if err := p.PublishOnce(cctx); err != nil && ctx.Err() == nil && time.Since(lastLog) > time.Minute {
			lastLog = time.Now()
			p.o.Log.Warn("api health publish failed", "err", err.Error())
		}
		cancel()
		select {
		case <-ctx.Done():
			return
		case <-t.C:
		}
	}
}

// ---------- Reader (controller) ----------

type ReaderOptions struct {
	Redis     redis.Cmdable
	Qid       string // default "main"
	DeadAfter time.Duration
	Now       func() time.Time
}

// Reader is an adapters.MetricsProvider over the pods' reports.
type Reader struct {
	o        ReaderOptions
	key      string
	mu       sync.Mutex
	lastSeen int64 // newest pod ts read, or the start of a grace (ms)
	everSeen bool  // a pod report was read at least once
	lastRead int64 // last successful read (ms), 0 = none
}

func NewReader(o ReaderOptions) *Reader {
	if o.Qid == "" {
		o.Qid = "main"
	}
	if o.DeadAfter <= 0 {
		o.DeadAfter = DefaultDeadAfter
	}
	if o.Now == nil {
		o.Now = time.Now
	}
	return &Reader{o: o, key: core.NewKeys(o.Qid).ApiHealth}
}

// Read pools the live pods; see the package doc for the dead-api rule.
func (r *Reader) Read(ctx context.Context) (*core.Health, error) {
	fields, err := r.o.Redis.HGetAll(ctx, r.key).Result()
	if err != nil {
		return nil, err
	}
	now := r.o.Now().UnixMilli()
	liveFrom := now - r.o.DeadAfter.Milliseconds()
	var stale []string
	var newest, total, err5xx int64
	var p95 float64
	live := 0
	for id, raw := range fields {
		var p podReport
		if json.Unmarshal([]byte(raw), &p) != nil || now-p.Ts > PruneAfter.Milliseconds() {
			stale = append(stale, id)
			continue
		}
		newest = max(newest, p.Ts)
		if p.Ts < liveFrom {
			continue
		}
		live++
		total += p.Total
		err5xx += p.Err5xx
		if p.Total > 0 {
			p95 = max(p95, p.P95Ms)
		}
	}
	if len(stale) > 0 {
		_ = r.o.Redis.HDel(ctx, r.key, stale...).Err() // best effort
	}
	r.mu.Lock()
	// grace: on the first read (a new leader) or after a gap in reads longer than DeadAfter (a Redis outage
	// stops the controller's ticks and the api's publishes alike), the pods get DeadAfter to beat again
	if r.lastRead == 0 || now-r.lastRead > r.o.DeadAfter.Milliseconds() {
		r.lastSeen = max(r.lastSeen, now)
	}
	r.lastRead = now
	r.lastSeen = max(r.lastSeen, newest)
	r.everSeen = r.everSeen || len(fields) > 0
	lastSeen, everSeen := r.lastSeen, r.everSeen
	r.mu.Unlock()
	if live > 0 {
		return &core.Health{Api5xxPct: Sample{Total: total, Err5xx: err5xx}.Api5xxPct(), HoldP95Ms: p95, Ts: newest}, nil
	}
	if !everSeen || now-lastSeen <= r.o.DeadAfter.Milliseconds() {
		return nil, nil // never seen an api, or within the grace / a lost hash: no data, the brake holds
	}
	return &core.Health{Api5xxPct: 100, Ts: now}, nil
}

// PodID is a default pod id: hostname (the container id in compose / ECS) and pid.
func PodID(hostname string, pid int) string { return hostname + ":" + strconv.Itoa(pid) }
