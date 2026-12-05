package httpapi

// The Cloudflare health breaker of the waiting room (GO-API-132 review C1, N1–N3). A real Cloudflare outage takes out
// the widget script and siteverify together: the page then cannot get a token and sends the sentinel
// TurnstileUnavailableToken. The server lets a join in without Turnstile (fail open: TURNSTILE_UNVERIFIED) only while
// the breaker is open GLOBALLY — a buyer's ad-blocker, a bot sending the sentinel, or one replica with broken egress
// gets nothing while Cloudflare answers.
//
// Who decides: only the active probe. Every TurnstileProbeEvery each queue-http process posts TurnstileProbeToken to
// siteverify over the probe's own small pool, from a background context with its own timeout. Unhealthy = network /
// DNS / TLS error, timeout, 5xx; any answer below 500 with a body (4xx and 429 included) is healthy. Real calls never
// open anything (a client can drive 429, internal-error, or our own deadline under a flood): an unanswered call only
// asks for an extra probe now, at most one per BreakerTriggerGap per process.
//
// Votes (review N2): a process votes unhealthy after BreakerOpenProbes consecutive unhealthy probes and healthy again
// after BreakerCloseProbes consecutive healthy ones (until then it keeps its vote). It writes its vote — and only on a
// probe result (N3) — as field {instance} = "u:<ms>" / "h:<ms>" of the hash BreakerVotesKey (hash TTL refreshed by
// each write; a field older than BreakerVoteTTL is ignored as absent, and nobody deletes another's field). Global open
// = at least 2 live voters unhealthy and a strict majority of live voters unhealthy; with a single live voter, its
// unhealthy vote is enough. Read with one HGETALL, cached ≤ BreakerCacheFor; Redis down → this process's own vote.
// A process whose own vote is unhealthy while the global state is closed answers 503 at once without calling
// siteverify (localOpen); it never accepts the sentinel for that.
//
// Transitions of the global state are reported once: BreakerStateKey holds the last global state; the process that
// swaps it (SET … GET) logs (ERROR on open), writes the audit limit record (rule turnstile.breaker) — every process
// keeps its gauge dticket_wr_turnstile_breaker_open on its latest view.
//
// In-flight siteverify calls are capped per process (TurnstileMaxInFlight); a call over the cap is shed: 503, not
// observed.

import (
	"context"
	"log/slog"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/google/uuid"
	"github.com/prometheus/client_golang/prometheus"
	"github.com/redis/go-redis/v9"

	"github.com/dticket/backend/internal/platform/auditlog"
	"github.com/dticket/backend/internal/platform/metrics"
	"github.com/dticket/backend/internal/wr/adapters"
)

const (
	// BreakerVotesKey / BreakerStateKey are global (Cloudflare is one dependency for every queue).
	BreakerVotesKey       = "wr:turnstile:votes"
	BreakerStateKey       = "wr:turnstile:state"
	BreakerVoteTTL        = 30 * time.Second
	breakerHashTTL        = 2 * BreakerVoteTTL
	TurnstileProbeTimeout = 2 * time.Second
	BreakerOpenProbes     = 3
	BreakerCloseProbes    = 2
	BreakerTriggerGap     = 2 * time.Second
	BreakerCacheFor       = 2 * time.Second
	TurnstileMaxInFlight  = 256
	breakerRedisTimeout   = 300 * time.Millisecond
	// BreakerVotePrune: a field this old (a replica gone without stop(): crash, kill) is deleted by any reader.
	BreakerVotePrune = 5 * time.Minute
)

// TurnstileProbeEvery is the probe period (a var: the int tests drive probes themselves).
var TurnstileProbeEvery = 10 * time.Second

// breakerOpenGauge: this process's latest view of the global state (1 open, 0 closed).
var breakerOpenGauge atomic.Int64

// localUnhealthyGauge: this process's own vote (1 = its probes see siteverify down). Per pod: a sick replica shows
// here while the global state stays closed. Not tied to readiness (an option: fail /readyz on it to drain a pod whose
// egress to Cloudflare is broken — it would also drain every pod in a real outage, so it is left off).
var localUnhealthyGauge atomic.Int64

func init() {
	metrics.Registry().MustRegister(prometheus.NewGaugeFunc(prometheus.GaugeOpts{
		Name: "dticket_wr_turnstile_breaker_open",
		Help: "1 while the waiting room's Cloudflare breaker is open globally (probes of a majority of queue-http see siteverify down: joins without a token fail open).",
	}, func() float64 { return float64(breakerOpenGauge.Load()) }))
	metrics.Registry().MustRegister(prometheus.NewGaugeFunc(prometheus.GaugeOpts{
		Name: "dticket_wr_turnstile_local_unhealthy",
		Help: "1 while this queue-http process's own probes see Cloudflare siteverify down (its vote), whatever the global state.",
	}, func() float64 { return float64(localUnhealthyGauge.Load()) }))
}

// TurnstileBreaker: see the file comment. A nil breaker is always closed and never caps.
type TurnstileBreaker struct {
	rdb      redis.Cmdable
	prober   adapters.TurnstileProber
	log      *slog.Logger
	now      func() time.Time
	instance string

	mu                    sync.Mutex
	unhealthy             bool // this process's vote
	badProbes, goodProbes int
	lastTrigger           time.Time
	cached                bool
	cachedAt              time.Time
	seen                  bool // the global state this process last saw (it swaps BreakerStateKey only on a change)

	sem     chan struct{}
	trigger chan struct{}

	quit     chan struct{}
	quitOnce sync.Once
	loop     sync.WaitGroup
}

func newTurnstileBreaker(rdb redis.Cmdable, v adapters.TurnstileVerifier, instanceID string, log *slog.Logger) *TurnstileBreaker {
	if instanceID == "" {
		instanceID = "queue-http"
	}
	b := &TurnstileBreaker{rdb: rdb, log: log, now: time.Now, instance: instanceID + ":" + uuid.NewString()[:8],
		sem: make(chan struct{}, TurnstileMaxInFlight), trigger: make(chan struct{}, 1), quit: make(chan struct{})}
	if p, ok := v.(adapters.TurnstileProber); ok {
		b.prober = p
	}
	return b
}

func (b *TurnstileBreaker) start() {
	if b == nil || b.prober == nil {
		return // the mock verifier: nothing to probe
	}
	b.loop.Add(1)
	go func() {
		defer b.loop.Done()
		t := time.NewTicker(TurnstileProbeEvery)
		defer t.Stop()
		for {
			select {
			case <-b.quit:
				return
			case <-t.C:
			case <-b.trigger:
			}
			b.ProbeOnce(context.Background())
		}
	}()
}

func (b *TurnstileBreaker) stop() {
	if b == nil {
		return
	}
	b.quitOnce.Do(func() { close(b.quit) })
	b.loop.Wait()
	if b.prober != nil { // only a prober ever voted: take this replica's vote out (its own field only)
		c, cancel := context.WithTimeout(context.Background(), breakerRedisTimeout)
		if err := b.rdb.HDel(c, BreakerVotesKey, b.instance).Err(); err != nil {
			b.log.Warn("turnstile breaker: own vote not removed at stop", "err", err.Error())
		}
		cancel()
	}
}

// tryAcquire takes one of the TurnstileMaxInFlight siteverify slots (false: shed the call).
func (b *TurnstileBreaker) tryAcquire() bool {
	if b == nil {
		return true
	}
	select {
	case b.sem <- struct{}{}:
		return true
	default:
		return false
	}
}

func (b *TurnstileBreaker) release() {
	if b != nil {
		<-b.sem
	}
}

// ProbeOnce runs one active probe (background context, own timeout), updates this process's vote and writes it.
func (b *TurnstileBreaker) ProbeOnce(ctx context.Context) {
	if b == nil || b.prober == nil {
		return
	}
	c, cancel := context.WithTimeout(context.WithoutCancel(ctx), TurnstileProbeTimeout)
	healthy := b.prober.Probe(c)
	cancel()
	b.applyProbe(ctx, healthy)
}

// applyProbe: the vote after one probe result, written to Redis (the only Redis write of the breaker besides the
// transition swap).
func (b *TurnstileBreaker) applyProbe(ctx context.Context, healthy bool) {
	b.mu.Lock()
	was := b.unhealthy
	if healthy {
		b.badProbes = 0
		b.goodProbes++
		if b.goodProbes >= BreakerCloseProbes {
			b.unhealthy = false
		}
	} else {
		b.goodProbes = 0
		b.badProbes++
		if b.badProbes >= BreakerOpenProbes {
			b.unhealthy = true
		}
	}
	if b.unhealthy != was {
		// the local vote changed: make a sick replica visible (log + per-pod gauge)
		if b.unhealthy {
			localUnhealthyGauge.Store(1)
			b.log.Error("turnstile breaker: this replica's probes see Cloudflare siteverify down (local vote unhealthy)", "instance", b.instance)
		} else {
			localUnhealthyGauge.Store(0)
			b.log.Warn("turnstile breaker: this replica's probes see Cloudflare siteverify again (local vote healthy)", "instance", b.instance)
		}
	}
	vote := "h:"
	if b.unhealthy {
		vote = "u:"
	}
	vote += strconv.FormatInt(b.now().UnixMilli(), 10)
	b.cachedAt = time.Time{} // the next Open reads the votes again
	b.mu.Unlock()
	c, cancel := context.WithTimeout(context.WithoutCancel(ctx), breakerRedisTimeout)
	_, err := b.rdb.TxPipelined(c, func(p redis.Pipeliner) error {
		p.HSet(c, BreakerVotesKey, b.instance, vote)
		p.PExpire(c, BreakerVotesKey, breakerHashTTL)
		return nil
	})
	cancel()
	if err != nil {
		b.log.Warn("turnstile breaker: vote not written", "err", err.Error())
	}
	b.Open(ctx) // report a global transition this vote caused
}

// Observe takes the outcome of one real siteverify call. An unanswered call never changes any vote: it only asks for
// a probe now (at most one per BreakerTriggerGap); it writes nothing to Redis.
func (b *TurnstileBreaker) Observe(_ context.Context, answered bool) {
	if b == nil || answered {
		return
	}
	b.mu.Lock()
	now := b.now()
	due := now.Sub(b.lastTrigger) >= BreakerTriggerGap
	if due {
		b.lastTrigger = now
	}
	b.mu.Unlock()
	if due {
		select {
		case b.trigger <- struct{}{}:
		default:
		}
	}
}

// LocalUnhealthy: this process's own vote (its probes see siteverify down).
func (b *TurnstileBreaker) LocalUnhealthy() bool {
	if b == nil {
		return false
	}
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.unhealthy
}

// Open: is the breaker open globally (votes, cached ≤ BreakerCacheFor; this process's own vote when Redis fails)?
func (b *TurnstileBreaker) Open(ctx context.Context) bool {
	if b == nil {
		return false
	}
	b.mu.Lock()
	if !b.cachedAt.IsZero() && b.now().Sub(b.cachedAt) <= BreakerCacheFor {
		v := b.cached
		b.mu.Unlock()
		return v
	}
	local := b.unhealthy
	b.mu.Unlock()
	c, cancel := context.WithTimeout(context.WithoutCancel(ctx), breakerRedisTimeout)
	votes, err := b.rdb.HGetAll(c, BreakerVotesKey).Result()
	cancel()
	open := local
	if err == nil {
		open = GlobalOpen(votes, b.now())
		b.prune(ctx, votes)
	}
	b.mu.Lock()
	b.cached, b.cachedAt = open, b.now()
	b.mu.Unlock()
	if open {
		breakerOpenGauge.Store(1)
	} else {
		breakerOpenGauge.Store(0)
	}
	b.mu.Lock()
	changed := err == nil && open != b.seen
	if err == nil {
		b.seen = open
	}
	b.mu.Unlock()
	if changed {
		b.reportTransition(ctx, open)
	}
	return open
}

// prune deletes fields older than BreakerVotePrune (replicas gone without stop()); best effort, never this
// replica's own live field.
func (b *TurnstileBreaker) prune(ctx context.Context, votes map[string]string) {
	var old []string
	for f, v := range votes {
		_, ts, ok := strings.Cut(v, ":")
		ms, err := strconv.ParseInt(ts, 10, 64)
		if !ok || err != nil || b.now().Sub(time.UnixMilli(ms)) > BreakerVotePrune {
			old = append(old, f)
		}
	}
	if len(old) == 0 {
		return
	}
	c, cancel := context.WithTimeout(context.WithoutCancel(ctx), breakerRedisTimeout)
	_ = b.rdb.HDel(c, BreakerVotesKey, old...).Err()
	cancel()
}

// GlobalOpen: the live votes (fields newer than BreakerVoteTTL) say open — at least 2 unhealthy and a strict
// majority unhealthy, or the single live voter unhealthy.
func GlobalOpen(votes map[string]string, now time.Time) bool {
	live, bad := 0, 0
	for _, v := range votes {
		state, ts, ok := strings.Cut(v, ":")
		if !ok {
			continue
		}
		ms, err := strconv.ParseInt(ts, 10, 64)
		if err != nil || now.Sub(time.UnixMilli(ms)) > BreakerVoteTTL {
			continue // stale: absent
		}
		live++
		if state == "u" {
			bad++
		}
	}
	if live == 1 {
		return bad == 1
	}
	return bad >= 2 && 2*bad > live
}

// reportTransition: the process that swaps BreakerStateKey reports the global change, once.
func (b *TurnstileBreaker) reportTransition(ctx context.Context, open bool) {
	state := "closed"
	if open {
		state = "open"
	}
	c, cancel := context.WithTimeout(context.WithoutCancel(ctx), breakerRedisTimeout)
	prev, err := b.rdb.SetArgs(c, BreakerStateKey, state, redis.SetArgs{Get: true}).Result()
	cancel()
	if err == redis.Nil {
		prev, err = "closed", nil // never set: it was closed
	}
	if err != nil || prev == state {
		return
	}
	status := "CLOSED"
	if open {
		status = "OPEN"
		b.log.Error("turnstile breaker OPEN: a majority of queue-http probes see Cloudflare siteverify down; joins without a token fail open (TURNSTILE_UNVERIFIED)",
			"instance", b.instance)
	} else {
		b.log.Info("turnstile breaker closed: Cloudflare siteverify answers again", "instance", b.instance)
	}
	if auditlog.Enabled() {
		auditlog.Limit(context.WithoutCancel(ctx), "turnstile.breaker", status, "", map[string]string{"instance": b.instance})
	}
}
