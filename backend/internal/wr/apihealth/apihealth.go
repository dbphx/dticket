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
	"errors"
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
	// MinSample: fleet-wide requests in the window before the 5xx rate or p95 count (GO-API-124 F1: 20; the
	// rate itself trips at core.TripPct). There is no absolute error count: 5 errors in a busy minute are noise.
	MinSample = 20
	// HangAfter: a request canceled by its client after running this long is still a fault (review round 1).
	HangAfter = 2 * time.Second
	// MainQid: the hash every pod beats into (liveness) and where orders without a queue are counted.
	MainQid = "main"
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

// Recorder keeps one bucket per second over Window, per queue: the order of an admission counts in the
// admission's queue (qid), an order without one in MainQid.
type Recorder struct {
	now func() time.Time
	// hangAfter: HangAfter (tests shorten it)
	hangAfter time.Duration
	mu        sync.Mutex
	queues    map[string]*[int(Window / time.Second)]bucket
}

func NewRecorder(now func() time.Time) *Recorder {
	if now == nil {
		now = time.Now
	}
	return &Recorder{now: now, hangAfter: HangAfter, queues: map[string]*[int(Window / time.Second)]bucket{}}
}

// Record adds one answer of the order route to MainQid (status ≥ 500 is a fault).
func (r *Recorder) Record(status int, latency time.Duration) { r.RecordFor(MainQid, status, latency) }

// RecordFor adds one answer of the order route to queue qid (status ≥ 500 is a fault).
func (r *Recorder) RecordFor(qid string, status int, latency time.Duration) {
	r.record(qid, status >= 500, latency)
}

func (r *Recorder) record(qid string, fault bool, latency time.Duration) {
	if qid == "" {
		qid = MainQid
	}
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
	q := r.queues[qid]
	if q == nil {
		q = new([int(Window / time.Second)]bucket)
		r.queues[qid] = q
	}
	b := &q[sec%int64(len(q))]
	if b.sec != sec {
		*b = bucket{sec: sec}
	}
	b.total++
	if fault {
		b.err5xx++
	}
	b.hist[i]++
}

// Snapshot sums MainQid's buckets of the last Window.
func (r *Recorder) Snapshot() Sample { return r.SnapshotFor(MainQid) }

// SnapshotFor sums queue qid's buckets of the last Window.
func (r *Recorder) SnapshotFor(qid string) Sample {
	now := r.now().Unix()
	oldest := now - int64(Window/time.Second) + 1
	var s Sample
	var hist Hist
	r.mu.Lock()
	if q := r.queues[qid]; q != nil {
		for _, b := range q {
			if b.total == 0 || b.sec < oldest || b.sec > now {
				continue
			}
			s.Total += b.total
			s.Err5xx += b.err5xx
			for i, n := range b.hist {
				hist[i] += n
			}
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

// Queues lists the queues with an answer inside the window; a queue idle for a whole window is forgotten.
func (r *Recorder) Queues() []string {
	oldest := r.now().Unix() - int64(Window/time.Second) + 1
	r.mu.Lock()
	defer r.mu.Unlock()
	var out []string
	for qid, q := range r.queues {
		live := false
		for _, b := range q {
			if b.total > 0 && b.sec >= oldest {
				live = true
				break
			}
		}
		if live {
			out = append(out, qid)
		} else if qid != MainQid {
			delete(r.queues, qid)
		}
	}
	return out
}

type statusWriter struct {
	http.ResponseWriter
	status int
	// head: the first bytes of a 5xx body (the contract error code)
	head []byte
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
	if w.status >= 500 && len(w.head) < 256 {
		w.head = append(w.head, b[:min(len(b), 256-len(w.head))]...)
	}
	return w.ResponseWriter.Write(b)
}

func (w *statusWriter) Unwrap() http.ResponseWriter { return w.ResponseWriter }

// backpressureCodes are 5xx answers the order route gives by design under contention, not faults: the
// buyer is told to retry in a second and nothing is broken (GO-API-124 F1).
//   - INVENTORY_BUSY (503): the sale lock / bucket row is contended (inventory.ErrBusy, lock_timeout,
//     statement_timeout of the hold).
//
// Every other 5xx is a fault: 500 INTERNAL, 502 / 504, a panic, and 503 SERVICE_UNAVAILABLE (the database
// cannot serve: overload or failover, the very condition the brake protects against).
var backpressureCodes = []string{"INVENTORY_BUSY"}

// Fault reports whether an order-route answer is a checkout fault: status ≥ 500 and not a back-pressure code.
func Fault(status int, body []byte) bool {
	if status < 500 {
		return false
	}
	var e struct {
		Error struct {
			Code string `json:"code"`
		} `json:"error"`
	}
	if status == http.StatusServiceUnavailable && json.Unmarshal(body, &e) == nil {
		for _, c := range backpressureCodes {
			if e.Error.Code == c {
				return false
			}
		}
	}
	return true
}

// Middleware records every answer of next into MainQid; see MiddlewareFor.
func (r *Recorder) Middleware(next http.Handler) http.Handler { return r.MiddlewareFor(next, nil) }

// MiddlewareFor records every answer of next in the queue qidOf names (MainQid when nil or ""). A request
// whose client went away (its context canceled) is not recorded at all: whatever the handler answered, the
// buyer hung up, which says nothing about checkout (GO-API-124 F1; a server-set deadline still counts), unless
// it had already run HangAfter or longer: then it is a fault (a hung checkout). A
// 503 of backpressureCodes counts as an answer, not a fault. A panic counts as a 500 and is re-raised for
// the recoverer.
func (r *Recorder) MiddlewareFor(next http.Handler, qidOf func(*http.Request) string) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		start := time.Now()
		sw := &statusWriter{ResponseWriter: w}
		defer func() {
			qid := MainQid
			if qidOf != nil {
				if q := qidOf(req); q != "" {
					qid = q
				}
			}
			if rec := recover(); rec != nil {
				r.record(qid, true, time.Since(start))
				panic(rec)
			}
			// a quick hang-up says nothing about checkout; a request that hung past hangAfter before the client gave
			// up is a hung checkout, which must still brake (review round 1)
			if errors.Is(req.Context().Err(), context.Canceled) {
				if time.Since(start) >= r.hangAfter {
					r.record(qid, true, time.Since(start))
				}
				return
			}
			st := sw.status
			if st == 0 {
				st = http.StatusOK
			}
			r.record(qid, Fault(st, sw.head), time.Since(start))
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
	o PublisherOptions
}

func NewPublisher(o PublisherOptions) *Publisher {
	if o.Qid == "" {
		o.Qid = MainQid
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
	return &Publisher{o: o}
}

// PublishOnce writes this pod's report into o.Qid's hash (always: the liveness beat) and into the hash of
// every other queue with an order in the window, and refreshes their TTL.
func (p *Publisher) PublishOnce(ctx context.Context) error {
	ts := p.o.Now().UnixMilli()
	pipe := p.o.Redis.Pipeline()
	put := func(qid string) {
		s := p.o.Recorder.SnapshotFor(qid)
		b, _ := json.Marshal(podReport{Ts: ts, Total: s.Total, Err5xx: s.Err5xx, Hist: s.Hist[:]})
		key := wrredis.NewKeys(qid).ApiHealth
		pipe.HSet(ctx, key, p.o.PodID, string(b))
		pipe.PExpire(ctx, key, hashTTL)
	}
	put(p.o.Qid)
	for _, qid := range p.o.Recorder.Queues() {
		if qid != p.o.Qid {
			put(qid)
		}
	}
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
	Redis redis.Cmdable
	// Qid: the queue whose orders are judged (default "main"). The api's liveness always comes from MainQid's
	// hash, which every pod beats into: a dead api is a global failure.
	Qid       string
	DeadAfter time.Duration
	// ReadPeriod: how often the controller calls Read (default 5 s); a longer gap is an outage.
	ReadPeriod time.Duration
	Now        func() time.Time
}

// Reader is an adapters.MetricsProvider over the pods' reports.
type Reader struct {
	o        ReaderOptions
	key      string // MainQid's hash: liveness (and main's own orders)
	qkey     string // the queue's hash: its orders' rate and p95 (== key for main)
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
	return &Reader{o: o, key: wrredis.NewKeys(MainQid).ApiHealth, qkey: wrredis.NewKeys(o.Qid).ApiHealth}
}

// Read pools the live pods; see the package doc for the dead-api rule. Liveness is read from MainQid's
// hash; the rate and p95 from the queue's own hash (only reports of live pods, so a queue whose last order
// left the window is healthy, not stale).
func (r *Reader) Read(ctx context.Context) (*core.Health, error) {
	fields, err := r.o.Redis.HGetAll(ctx, r.key).Result()
	if err == nil && r.qkey != r.key {
		var qf map[string]string
		qf, err = r.o.Redis.HGetAll(ctx, r.qkey).Result()
		if err == nil {
			return r.pool(ctx, fields, qf)
		}
	}
	if err != nil {
		r.mu.Lock()
		r.okSince = 0 // Redis unreadable: the api could not publish either
		r.mu.Unlock()
		return nil, err
	}
	return r.pool(ctx, fields, fields)
}

type pooled struct {
	newest, total, err5xx int64
	hist                  Hist
	live                  int
	stale                 []string
}

func (r *Reader) sum(fields map[string]string, now int64) pooled {
	liveFrom := now - r.o.DeadAfter.Milliseconds()
	var p pooled
	for id, raw := range fields {
		var rep podReport
		if json.Unmarshal([]byte(raw), &rep) != nil || now-rep.Ts > PruneAfter.Milliseconds() {
			p.stale = append(p.stale, id)
			continue
		}
		p.newest = max(p.newest, rep.Ts)
		if rep.Ts < liveFrom {
			continue
		}
		p.live++
		p.total += rep.Total
		p.err5xx += rep.Err5xx
		for i := 0; i < len(p.hist) && i < len(rep.Hist); i++ {
			p.hist[i] += rep.Hist[i]
		}
	}
	return p
}

func (r *Reader) pool(ctx context.Context, mainFields, qFields map[string]string) (*core.Health, error) {
	now := r.o.Now().UnixMilli()
	beat := r.sum(mainFields, now)
	q := beat
	if r.qkey != r.key {
		q = r.sum(qFields, now)
		if len(q.stale) > 0 {
			_ = r.o.Redis.HDel(ctx, r.qkey, q.stale...).Err() // best effort
		}
	}
	if len(beat.stale) > 0 {
		_ = r.o.Redis.HDel(ctx, r.key, beat.stale...).Err() // best effort
	}
	r.mu.Lock()
	// a new run of good reads: the first read (new leader), after a failed read, or after a gap longer
	// than 1.5 read periods (the tick failed: Redis down, so the api could not publish either)
	if r.okSince == 0 || now-r.lastRead > r.o.ReadPeriod.Milliseconds()*3/2 {
		r.okSince = now
	}
	r.lastRead = now
	r.lastSeen = max(r.lastSeen, beat.newest)
	r.everSeen = r.everSeen || len(mainFields) > 0
	silentFrom, everSeen := max(r.lastSeen, r.okSince), r.everSeen
	r.mu.Unlock()
	if beat.live > 0 {
		h := &core.Health{Ts: max(beat.newest, q.newest)}
		switch {
		case q.total >= MinSample:
			h.Api5xxPct = Sample{Total: q.total, Err5xx: q.err5xx}.Api5xxPct()
			h.HoldP95Ms = q.hist.P95Ms()
		case q.err5xx > 0:
			// too few requests to judge, but some failed: hold (a low-traffic broken checkout must not be
			// reported healthy and released)
			return nil, nil
		}
		return h, nil
	}
	if !everSeen || now-silentFrom <= r.o.DeadAfter.Milliseconds() {
		return nil, nil // never seen an api, or not silent for DeadAfter of readable Redis: the brake holds
	}
	return &core.Health{Api5xxPct: 100, Down: true, Ts: now}, nil
}

// PodID is a default pod id: hostname (the container id in compose / ECS) and pid.
func PodID(hostname string, pid int) string { return hostname + ":" + strconv.Itoa(pid) }
