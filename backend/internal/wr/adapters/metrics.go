package adapters

import (
	"context"
	"errors"
	"math"
	"strconv"
	"sync"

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

type RealMetrics struct{}

func (RealMetrics) Read(context.Context) (*core.Health, error) {
	// TODO(spec 05 §7): read health from CloudWatch.
	return nil, errors.New("not implemented: CloudWatch metrics (spec 05 §7)")
}
