package httpapi

import (
	"context"
	"math"
	"strconv"
	"time"

	"github.com/redis/go-redis/v9"

	"github.com/dticket/backend/internal/platform/auditlog"
	"github.com/dticket/backend/internal/wr/core"
)

// Limit is N requests per Window per account (a fixed window from the first request); N 0 = off.
type Limit struct {
	N      int
	Window time.Duration
}

// AccountLimits are queue-http's per-account limits beside join's (GO-API-124 F6, stress R5). The edge limits
// per client IP (nginx); these hold an account that spreads over many IPs.
type AccountLimits struct{ Me, Redeem, Release Limit }

// DefaultAccountLimits: /me 10 per 20 s (the page polls it rarely: bootstrap, rechecks; ≥ 2 s apart on average,
// reloads allowed), /redeem 300 per minute (the page retries on the hint: RATE ≥ 0.35 s, so at most ~172 a
// minute; CHECKOUT_FULL ≥ 2 s; review round 1 raised it from 60, which real buyers could reach), /release 10 per
// minute. WR_RL_ME / WR_RL_REDEEM / WR_RL_RELEASE ("N/window", e.g. "10/20s") override them (config).
func DefaultAccountLimits() AccountLimits {
	return AccountLimits{Me: Limit{N: 10, Window: 20 * time.Second}, Redeem: Limit{N: 300, Window: time.Minute},
		Release: Limit{N: 10, Window: time.Minute}}
}

// withDefaults fills each zero Limit with its default (N 0 with a window is "off", kept).
func (l AccountLimits) withDefaults() AccountLimits {
	d := DefaultAccountLimits()
	for _, p := range []struct{ v, def *Limit }{{&l.Me, &d.Me}, {&l.Redeem, &d.Redeem}, {&l.Release, &d.Release}} {
		if *p.v == (Limit{}) {
			*p.v = *p.def
		}
	}
	return l
}

// limitAccount counts one request of route for cid in queue keys k (INCR + EXPIRE NX + PTTL in one MULTI, like
// join's) and refuses it over the limit: 429 RATE_LIMITED, Retry-After and details.retryAfterMs = the rest of
// the window. A Redis error lets the request through (the route's own Redis call answers for Redis).
func limitAccount(ctx context.Context, rdb redis.Cmdable, k core.Keys, route, cid string, l Limit) error {
	if l.N <= 0 || l.Window <= 0 || cid == "" {
		return nil
	}
	key := k.Prefix + "rl:" + route + ":" + cid
	var incr *redis.IntCmd
	var pttl *redis.DurationCmd
	if _, err := rdb.TxPipelined(ctx, func(p redis.Pipeliner) error {
		incr = p.Incr(ctx, key)
		p.ExpireNX(ctx, key, l.Window)
		pttl = p.PTTL(ctx, key)
		return nil
	}); err != nil {
		return nil
	}
	if incr.Val() <= int64(l.N) {
		return nil
	}
	ms := int64(pttl.Val() / time.Millisecond)
	if ms <= 0 {
		ms = l.Window.Milliseconds()
	}
	// an account over its limit is an abuse signal: one limit record (queued in memory, never waited for)
	if auditlog.Enabled() {
		auditlog.Limit(ctx, "wr.account_limit", "REFUSED", string(core.ErrRateLimited), map[string]string{"route": route,
			"limit": strconv.Itoa(l.N), "windowS": strconv.Itoa(int(l.Window / time.Second)), "count": strconv.FormatInt(incr.Val(), 10)})
	}
	return wrError(core.ErrRateLimited, map[string]any{"retryAfterMs": ms}, withRetryAfter(max(1, int(math.Ceil(float64(ms)/1000)))))
}
