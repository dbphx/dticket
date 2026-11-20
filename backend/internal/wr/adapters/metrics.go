package adapters

import (
	"context"
	"math"
	"strconv"
	"sync"
	"time"

	"github.com/dticket/backend/internal/wr/core"
	"github.com/redis/go-redis/v9"
)

type MetricsProvider interface {
	// Read returns the latest health, or nil when there is none.
	Read(ctx context.Context) (*core.Health, error)
}

// DevMetrics is in-memory health; the /internal/dev/health route calls Set.
type DevMetrics struct {
	mu    sync.Mutex
	value *core.Health
}

func (m *DevMetrics) Set(h core.Health) {
	m.mu.Lock()
	m.value = &h
	m.mu.Unlock()
}

func (m *DevMetrics) Read(context.Context) (*core.Health, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.value == nil {
		return nil, nil
	}
	h := *m.value
	return &h, nil
}

// RedisHealthMetrics is dev/mock health shared across processes: /internal/dev/health runs in queue-http,
// the brake in the controller, so the route also writes wr:{qid}:health (spec 06 §5.3) and the controller reads it here.
type RedisHealthMetrics struct {
	rdb redis.Cmdable
	key string
}

func NewRedisHealthMetrics(rdb redis.Cmdable, qid string) *RedisHealthMetrics {
	if qid == "" {
		qid = "main"
	}
	return &RedisHealthMetrics{rdb: rdb, key: core.NewKeys(qid).Health}
}

func fnum(f float64) string { return strconv.FormatFloat(f, 'f', -1, 64) }

func (m *RedisHealthMetrics) Write(ctx context.Context, h core.Health) error {
	return m.rdb.HSet(ctx, m.key, map[string]any{
		"holdP95Ms": fnum(h.HoldP95Ms), "pgCpu": fnum(h.PgCpu), "api5xxPct": fnum(h.Api5xxPct), "ts": strconv.FormatInt(h.Ts, 10),
	}).Err()
}

func (m *RedisHealthMetrics) Read(ctx context.Context) (*core.Health, error) {
	h, err := m.rdb.HGetAll(ctx, m.key).Result()
	if err != nil {
		return nil, err
	}
	if _, ok := h["ts"]; !ok {
		return nil, nil
	}
	var v [4]float64
	for i, f := range []string{"holdP95Ms", "pgCpu", "api5xxPct", "ts"} {
		n, err := strconv.ParseFloat(h[f], 64)
		if err != nil || math.IsNaN(n) || math.IsInf(n, 0) {
			return nil, nil
		}
		v[i] = n
	}
	return &core.Health{HoldP95Ms: v[0], PgCpu: v[1], Api5xxPct: v[2], Ts: int64(v[3])}, nil
}

// PreferFresh reads Override first and uses it while its ts is at most MaxAge old (default 30 s, the §6.4
// staleness); otherwise Base. cmd/queue uses it in METRICS_MODE=mock: the dev route's health
// (RedisHealthMetrics, written by tests and tools) overrides the api's own report (apihealth.Reader).
// In METRICS_MODE=real there is no external pipeline yet (CloudWatch / PG CPU, spec 05 §7): New leaves
// Metrics nil and cmd/queue reads the api's report alone.
type PreferFresh struct {
	Override, Base MetricsProvider
	MaxAge         time.Duration
	Now            func() time.Time
}

func (m PreferFresh) Read(ctx context.Context) (*core.Health, error) {
	maxAge, now := m.MaxAge, m.Now
	if maxAge <= 0 {
		maxAge = 30 * time.Second
	}
	if now == nil {
		now = time.Now
	}
	if m.Override != nil {
		h, err := m.Override.Read(ctx)
		if err == nil && h != nil && now().UnixMilli()-h.Ts <= maxAge.Milliseconds() {
			return h, nil
		}
	}
	if m.Base == nil {
		return nil, nil
	}
	return m.Base.Read(ctx)
}
