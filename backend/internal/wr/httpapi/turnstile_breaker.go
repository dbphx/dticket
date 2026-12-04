package httpapi

// The Cloudflare health breaker of the waiting room (GO-API-132 review C1). A real Cloudflare outage takes out the
// widget script and siteverify together: the page then cannot get a token and sends the sentinel
// TurnstileUnavailableToken. The server lets a join in without Turnstile (fail open: TURNSTILE_UNVERIFIED) only
// while this breaker is open, i.e. only while queue-http itself sees siteverify down — so a buyer's ad-blocker, or
// a bot sending the sentinel, gets nothing while Cloudflare is healthy.
//
// Health = an active probe plus the passive outcomes of real checks:
//   - probe: every TurnstileProbeEvery each queue-http process posts TurnstileProbeToken to siteverify with its
//     secret (adapters.TurnstileProber); a JSON answer (success:false included) is healthy, a network error,
//     timeout (TurnstileProbeTimeout), 5xx or 429 is not;
//   - passive: every real siteverify call reports healthy (it answered) or unhealthy (Unavailable).
//
// Open after BreakerOpenProbes consecutive unhealthy probes, or BreakerOpenCalls consecutive unhealthy calls within
// BreakerCallWindow; close after BreakerCloseProbes consecutive healthy probes. The state is shared through one
// Redis key (BreakerKey, "1" with TTL BreakerTTL, set by whoever opens it and refreshed by each unhealthy probe;
// deleted by whoever closes it) so every replica agrees; a replica reads it at most every BreakerCacheFor. With
// Redis down each process falls back on its own view. Transitions (as each process observes them): an ERROR /
// INFO log, an audit limit record (rule turnstile.breaker, status OPEN / CLOSED) and the gauge
// dticket_wr_turnstile_breaker_open.

import (
	"context"
	"errors"
	"log/slog"
	"sync"
	"sync/atomic"
	"time"

	"github.com/prometheus/client_golang/prometheus"
	"github.com/redis/go-redis/v9"

	"github.com/dticket/backend/internal/platform/auditlog"
	"github.com/dticket/backend/internal/platform/metrics"
	"github.com/dticket/backend/internal/wr/adapters"
)

const (
	// BreakerKey is global (Cloudflare is one dependency for every queue).
	BreakerKey            = "wr:turnstile:breaker"
	BreakerTTL            = 30 * time.Second
	TurnstileProbeEvery   = 10 * time.Second
	TurnstileProbeTimeout = 2 * time.Second
	BreakerOpenProbes     = 3
	BreakerOpenCalls      = 20
	BreakerCallWindow     = 30 * time.Second
	BreakerCloseProbes    = 2
	BreakerCacheFor       = 2 * time.Second
	breakerRedisTimeout   = 300 * time.Millisecond
)

// breakerOpenGauge: this process's latest view of the shared state (1 open, 0 closed).
var breakerOpenGauge atomic.Int64

func init() {
	metrics.Registry().MustRegister(prometheus.NewGaugeFunc(prometheus.GaugeOpts{
		Name: "dticket_wr_turnstile_breaker_open",
		Help: "1 while the waiting room's Cloudflare breaker is open (siteverify unreachable: joins without a token fail open).",
	}, func() float64 { return float64(breakerOpenGauge.Load()) }))
}

// TurnstileBreaker: see the file comment. A nil breaker is always closed.
type TurnstileBreaker struct {
	rdb    redis.Cmdable
	prober adapters.TurnstileProber
	log    *slog.Logger
	now    func() time.Time

	mu                    sync.Mutex
	localOpen             bool
	badProbes, goodProbes int
	badCalls              int
	firstBadCall          time.Time
	cached                bool
	cachedAt              time.Time
	seen                  bool // the last state this process reported (transitions)

	quit     chan struct{}
	quitOnce sync.Once
	loop     sync.WaitGroup
}

func newTurnstileBreaker(rdb redis.Cmdable, v adapters.TurnstileVerifier, log *slog.Logger) *TurnstileBreaker {
	b := &TurnstileBreaker{rdb: rdb, log: log, now: time.Now, quit: make(chan struct{})}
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
				b.ProbeOnce(context.Background())
			}
		}
	}()
}

func (b *TurnstileBreaker) stop() {
	if b == nil {
		return
	}
	b.quitOnce.Do(func() { close(b.quit) })
	b.loop.Wait()
}

// ProbeOnce runs one active probe and applies it (the loop calls it; tests drive it directly).
func (b *TurnstileBreaker) ProbeOnce(ctx context.Context) {
	if b == nil || b.prober == nil {
		return
	}
	c, cancel := context.WithTimeout(ctx, TurnstileProbeTimeout)
	healthy := b.prober.Probe(c)
	cancel()
	b.mu.Lock()
	if healthy {
		b.badProbes = 0
		b.goodProbes++
		enough, local := b.goodProbes >= BreakerCloseProbes, b.localOpen
		b.mu.Unlock()
		if enough && (local || b.Open(ctx)) {
			b.setClosed(ctx)
		}
		return
	}
	b.goodProbes = 0
	b.badProbes++
	openIt := b.badProbes >= BreakerOpenProbes // refreshes the shared key on every further bad probe
	b.mu.Unlock()
	if openIt {
		b.setOpen(ctx, "probe")
	}
}

// Observe feeds the outcome of one real siteverify call: answered (pass, fail, misconfigured) or not.
func (b *TurnstileBreaker) Observe(ctx context.Context, answered bool) {
	if b == nil {
		return
	}
	b.mu.Lock()
	if answered {
		b.badCalls = 0
		b.mu.Unlock()
		return
	}
	now := b.now()
	if b.badCalls == 0 || now.Sub(b.firstBadCall) > BreakerCallWindow {
		b.badCalls, b.firstBadCall = 0, now
	}
	b.badCalls++
	openIt := b.badCalls >= BreakerOpenCalls
	b.mu.Unlock()
	if openIt {
		b.setOpen(ctx, "calls")
	}
}

// Open: is the breaker open (shared state, cached ≤ BreakerCacheFor; this process's view when Redis fails)?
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
	b.mu.Unlock()
	c, cancel := context.WithTimeout(ctx, breakerRedisTimeout)
	n, err := b.rdb.Exists(c, BreakerKey).Result()
	cancel()
	b.mu.Lock()
	open := n > 0
	if err != nil && !errors.Is(err, redis.Nil) {
		open = b.localOpen
	}
	b.cached, b.cachedAt = open, b.now()
	b.mu.Unlock()
	b.report(ctx, open, "shared")
	return open
}

func (b *TurnstileBreaker) setOpen(ctx context.Context, why string) {
	b.mu.Lock()
	b.localOpen = true
	b.cached, b.cachedAt = true, b.now()
	b.mu.Unlock()
	c, cancel := context.WithTimeout(context.WithoutCancel(ctx), breakerRedisTimeout)
	if err := b.rdb.Set(c, BreakerKey, "1", BreakerTTL).Err(); err != nil {
		b.log.Warn("turnstile breaker: shared state not written; this process only", "err", err.Error())
	}
	cancel()
	b.report(ctx, true, why)
}

func (b *TurnstileBreaker) setClosed(ctx context.Context) {
	b.mu.Lock()
	b.localOpen = false
	b.badCalls = 0
	b.cached, b.cachedAt = false, b.now()
	b.mu.Unlock()
	c, cancel := context.WithTimeout(context.WithoutCancel(ctx), breakerRedisTimeout)
	if err := b.rdb.Del(c, BreakerKey).Err(); err != nil {
		b.log.Warn("turnstile breaker: shared state not cleared", "err", err.Error())
	}
	cancel()
	b.report(ctx, false, "probe")
}

// report logs / audits / sets the gauge when this process sees the state change.
func (b *TurnstileBreaker) report(ctx context.Context, open bool, why string) {
	b.mu.Lock()
	changed := open != b.seen
	b.seen = open
	b.mu.Unlock()
	if open {
		breakerOpenGauge.Store(1)
	} else {
		breakerOpenGauge.Store(0)
	}
	if !changed {
		return
	}
	status := "CLOSED"
	if open {
		status = "OPEN"
		b.log.Error("turnstile breaker OPEN: Cloudflare siteverify unreachable; joins without a token fail open (TURNSTILE_UNVERIFIED)", "why", why)
	} else {
		b.log.Info("turnstile breaker closed: Cloudflare siteverify answers again", "why", why)
	}
	if auditlog.Enabled() {
		auditlog.Limit(context.WithoutCancel(ctx), "turnstile.breaker", status, "", map[string]string{"why": why})
	}
}
