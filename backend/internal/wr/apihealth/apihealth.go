// Package apihealth is the producer of the auto-brake's input (spec 06 §6.4, chaos CH-09).
//
// Each api pod records its order-route outcomes and latency in a rolling 60 s window (Recorder) and
// publishes a summary every second (Publisher) into the HASH wr:{qid}:apiHealth, one field per pod:
// {"ts","total","err5xx","hist"} (hist: latency bucket counts). The controller's Reader pools the live pods
// into one core.Health for core.NextBrake: api5xxPct over all their order requests, holdP95Ms from the
// pooled histogram (weighted by request count). Neither counts below a minimum sample (MinSample
// requests fleet-wide in the window; MinErrors 5xx count on their own): one failure or one slow request in
// a quiet minute must not brake a sale. Below the floor with some 5xx the Reader holds (nil), it does not
// report healthy.
//
// A dead api cannot report its own 5xx. So when every pod has been silent for DeadAfter, the Reader
// answers api5xxPct = 100 with a fresh ts (checkout is down), and the brake goes to 0. That is
// deliberately not §6.4's "health.ts older than 30 s → hold": stale data from a working pipeline still
// holds, but a missing heartbeat from the api itself is a measurement, not a gap. A stack where no api
// has ever published (no field ever seen) has no data and holds.
//
// Silence is measured from the later of the api's last beat and the start of the controller's current run
// of successful reads. A failed read, or a gap between reads longer than 1.5 read periods (the tick itself
// failed: Redis down), restarts that run. A Redis outage stops the api's publishes and the controller's
// reads alike, so an outage of any length never turns into "api silent" by itself; a new leader likewise
// gives the api DeadAfter of its own reads.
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

	"github.com/dticket/backend/internal/contracts/wrredis"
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
	// DefaultReadPeriod: the controller reads every 5 ticks of 1 s (brake evaluation).
	DefaultReadPeriod = 5 * time.Second
	// MinSample: fleet-wide requests in the window before the 5xx rate or p95 count.
	MinSample = 50
	// MinErrors: this many 5xx in the window count as a rate whatever the volume.
	MinErrors = 5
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

// Hist is a latency histogram: counts per boundsMs bucket, the last one is the overflow.
type Hist [len(boundsMs) + 1]int64

// P95Ms is the upper bound of the bucket holding the 95th percentile (0 without samples).
func (h Hist) P95Ms() float64 {
	var total int64
	for _, n := range h {
		total += n
	}
	if total == 0 {
		return 0
	}
	rank := int64(math.Ceil(0.95 * float64(total)))
	var cum int64
	for i, n := range h {
		cum += n
		if cum >= rank {
			if i < len(boundsMs) {
				return boundsMs[i]
			}
			break
		}
	}
	return overflowMs
}

// Sample is a pod's summary of the window.
type Sample struct {
	Total, Err5xx int64
	P95Ms         float64
	Hist          Hist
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
	var hist Hist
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
	s.Hist = hist
	s.P95Ms = hist.P95Ms()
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
	Hist   []int64 `json:"hist"`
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
	return &Publisher{o: o, key: wrredis.NewKeys(o.Qid).ApiHealth}
}

// PublishOnce writes this pod's report and refreshes the hash TTL.
func (p *Publisher) PublishOnce(ctx context.Context) error {
	s := p.o.Recorder.Snapshot()
	b, _ := json.Marshal(podReport{Ts: p.o.Now().UnixMilli(), Total: s.Total, Err5xx: s.Err5xx, Hist: s.Hist[:]})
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
	// ReadPeriod: how often the controller calls Read (default 5 s); a longer gap is an outage.
	ReadPeriod time.Duration
	Now        func() time.Time
}

// Reader is an adapters.MetricsProvider over the pods' reports.
type Reader struct {
	o        ReaderOptions
	key      string
	mu       sync.Mutex
	lastSeen int64 // newest pod ts read (ms)
	everSeen bool  // a pod report was read at least once
	lastRead int64 // last successful read (ms), 0 = none
	okSince  int64 // start of the current run of successful, regular reads (ms), 0 = none
}

func NewReader(o ReaderOptions) *Reader {
	if o.Qid == "" {
		o.Qid = "main"
	}
	if o.DeadAfter <= 0 {
		o.DeadAfter = DefaultDeadAfter
	}
	if o.ReadPeriod <= 0 {
		o.ReadPeriod = DefaultReadPeriod
	}
	if o.Now == nil {
		o.Now = time.Now
	}
	return &Reader{o: o, key: wrredis.NewKeys(o.Qid).ApiHealth}
}

// Read pools the live pods; see the package doc for the dead-api rule.
func (r *Reader) Read(ctx context.Context) (*core.Health, error) {
	fields, err := r.o.Redis.HGetAll(ctx, r.key).Result()
	if err != nil {
		r.mu.Lock()
		r.okSince = 0 // Redis unreadable: the api could not publish either
		r.mu.Unlock()
		return nil, err
	}
	now := r.o.Now().UnixMilli()
	liveFrom := now - r.o.DeadAfter.Milliseconds()
	var stale []string
	var newest, total, err5xx int64
	var hist Hist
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
		for i := 0; i < len(hist) && i < len(p.Hist); i++ {
			hist[i] += p.Hist[i]
		}
	}
	if len(stale) > 0 {
		_ = r.o.Redis.HDel(ctx, r.key, stale...).Err() // best effort
	}
	r.mu.Lock()
	// a new run of good reads: the first read (new leader), after a failed read, or after a gap longer
	// than 1.5 read periods (the tick failed: Redis down, so the api could not publish either)
	if r.okSince == 0 || now-r.lastRead > r.o.ReadPeriod.Milliseconds()*3/2 {
		r.okSince = now
	}
	r.lastRead = now
	r.lastSeen = max(r.lastSeen, newest)
	r.everSeen = r.everSeen || len(fields) > 0
	silentFrom, everSeen := max(r.lastSeen, r.okSince), r.everSeen
	r.mu.Unlock()
	if live > 0 {
		h := &core.Health{Ts: newest}
		switch {
		case total >= MinSample || err5xx >= MinErrors:
			h.Api5xxPct = Sample{Total: total, Err5xx: err5xx}.Api5xxPct()
		case err5xx > 0:
			// too few requests to judge, but some failed: hold (a low-traffic broken checkout must not be
			// reported healthy and released)
			return nil, nil
		}
		if total >= MinSample {
			h.HoldP95Ms = hist.P95Ms()
		}
		return h, nil
	}
	if !everSeen || now-silentFrom <= r.o.DeadAfter.Milliseconds() {
		return nil, nil // never seen an api, or not silent for DeadAfter of readable Redis: the brake holds
	}
	return &core.Health{Api5xxPct: 100, Ts: now}, nil
}

// PodID is a default pod id: hostname (the container id in compose / ECS) and pid.
func PodID(hostname string, pid int) string { return hostname + ":" + strconv.Itoa(pid) }
