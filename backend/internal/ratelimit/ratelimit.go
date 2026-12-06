// Package ratelimit is a per-key Redis token bucket for buyer routes (07 §8.1): POST /v1/me/orders and
// POST /v1/me/orders/{id}/payments 10/min, GET /v1/me/orders/{id} 2/s per customer → 429 RATE_LIMITED with
// Retry-After. It fails open: when Redis cannot answer (down, slow past callTimeout) the request passes, a
// WARN is logged and FailOpen is incremented — a limiter must never take checkout down (the guard's valve 2
// and the inventory transaction still bound what a request can do).
//
// The OTP limiter of identity (sliding windows per destination / IP, fail closed) and the guard's hold
// bucket (admission-scoped, with PG / in-process fallbacks) answer different questions and are not reused.
package ratelimit

import (
	"context"
	"log/slog"
	"math"
	"net/http"
	"strconv"
	"sync/atomic"
	"time"

	"github.com/redis/go-redis/v9"

	"github.com/dticket/backend/internal/api"
	"github.com/dticket/backend/internal/platform/auditlog"
)

// FailOpen counts requests let through because Redis could not answer: the metric
// dticket_ratelimit_fail_open_total (exported by metrics.go).
var FailOpen atomic.Int64

// callTimeout bounds one limiter call: past it the request passes (fail open).
const callTimeout = 200 * time.Millisecond

// Limit is one bucket shape: Burst tokens, refilled at Rate tokens per second.
type Limit struct {
	Name  string
	Rate  float64
	Burst int
}

// The buyer limits (07 §8.1).
var (
	OrderCreate   = Limit{Name: "order.create", Rate: 10.0 / 60, Burst: 10}
	PaymentCreate = Limit{Name: "payment.create", Rate: 10.0 / 60, Burst: 10}
	OrderGet      = Limit{Name: "order.get", Rate: 2, Burst: 2}
	// OrderList: GET /v1/me/orders (the "Đơn hàng" tab and its "Xem thêm" pages)
	OrderList = Limit{Name: "order.list", Rate: 1, Burst: 5}
)

// bucketScript: KEYS[1] hash {t: tokens, ts: ms}; ARGV rate (tokens per ms), burst. Clock: Redis TIME, so
// every api task shares one clock. Returns 0 (allowed, one token taken) or the ms until a token is back.
var bucketScript = redis.NewScript(`
local rate = tonumber(ARGV[1])
local burst = tonumber(ARGV[2])
local t = redis.call('TIME')
local now = tonumber(t[1]) * 1000 + math.floor(tonumber(t[2]) / 1000)
local v = redis.call('HMGET', KEYS[1], 't', 'ts')
local tokens = tonumber(v[1])
local ts = tonumber(v[2])
if tokens == nil or ts == nil then
  tokens = burst
  ts = now
end
if now > ts then
  tokens = math.min(burst, tokens + (now - ts) * rate)
end
local wait = 0
if tokens >= 1 then
  tokens = tokens - 1
else
  wait = math.ceil((1 - tokens) / rate)
end
redis.call('HSET', KEYS[1], 't', tostring(tokens), 'ts', tostring(now))
redis.call('PEXPIRE', KEYS[1], math.ceil((burst - tokens) / rate) + 1000)
return wait
`)

// Limiter checks buckets in Redis. Use a client without command retries (the script is not idempotent).
type Limiter struct {
	rdb redis.Scripter
	log *slog.Logger
}

func New(rdb redis.Scripter, log *slog.Logger) *Limiter {
	if log == nil {
		log = slog.Default()
	}
	return &Limiter{rdb: rdb, log: log}
}

// Key is the Redis key of one bucket.
func Key(lim Limit, key string) string { return "rl:" + lim.Name + ":" + key }

// Allow takes one token of key's bucket. ok = false: refused, retry after wait. Redis failure: ok (fail open).
func (l *Limiter) Allow(ctx context.Context, lim Limit, key string) (ok bool, wait time.Duration) {
	ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), callTimeout)
	defer cancel()
	ms, err := bucketScript.Run(ctx, l.rdb, []string{Key(lim, key)}, lim.Rate/1000, lim.Burst).Int64()
	if err != nil {
		FailOpen.Add(1)
		l.log.Warn("rate limit unavailable, request let through", "limit", lim.Name, "err", err.Error())
		return true, 0
	}
	if ms <= 0 {
		return true, 0
	}
	return false, time.Duration(ms) * time.Millisecond
}

// Middleware refuses a request over its key's limit with 429 RATE_LIMITED and Retry-After (whole seconds,
// at least 1). key returns the bucket owner (the customer id: mount after auth); "" is not limited.
func (l *Limiter) Middleware(lim Limit, key func(*http.Request) string) func(http.Handler) http.Handler {
	return func(next http.Handler) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if k := key(r); k != "" {
				if ok, wait := l.Allow(r.Context(), lim, k); !ok {
					secs := int(math.Ceil(wait.Seconds()))
					if secs < 1 {
						secs = 1
					}
					w.Header().Set("Retry-After", strconv.Itoa(secs))
					api.RenderError(w, http.StatusTooManyRequests, "RATE_LIMITED", "Too many requests, slow down.",
						map[string]any{"retryAfterSeconds": secs})
					// a customer over a limit is an abuse signal: one limit record (queued in memory)
					if auditlog.Enabled() {
						auditlog.Limit(r.Context(), "rate_limit", "REFUSED", "RATE_LIMITED", map[string]string{"limit": lim.Name})
					}
					return
				}
			}
			next.ServeHTTP(w, r)
		})
	}
}
