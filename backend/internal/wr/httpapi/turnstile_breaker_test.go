package httpapi

import (
	"context"
	"log/slog"
	"sync/atomic"
	"testing"
	"time"

	"github.com/redis/go-redis/v9"
	"github.com/stretchr/testify/require"

	"github.com/dticket/backend/internal/wr/adapters"
)

type fakeProber struct{ healthy atomic.Bool }

func (p *fakeProber) Probe(context.Context) bool { return p.healthy.Load() }

// a breaker whose Redis is unreachable: every decision rests on this process's own view (the fallback)
func offlineBreaker(t *testing.T) (*TurnstileBreaker, *fakeProber, *time.Time) {
	t.Helper()
	rdb := redis.NewClient(&redis.Options{Addr: "127.0.0.1:1", DialTimeout: 20 * time.Millisecond, MaxRetries: -1})
	t.Cleanup(func() { _ = rdb.Close() })
	p := &fakeProber{}
	p.healthy.Store(true)
	b := newTurnstileBreaker(rdb, adapters.MockTurnstileVerifier{}, slog.New(slog.DiscardHandler))
	b.prober = p
	now := time.Date(2026, 12, 4, 10, 0, 0, 0, time.UTC)
	b.now = func() time.Time { return now }
	return b, p, &now
}

// expire the ≤ 2 s cache so Open reads the state again
func (b *TurnstileBreaker) forgetCache() {
	b.mu.Lock()
	b.cachedAt = time.Time{}
	b.mu.Unlock()
}

func TestBreakerProbesOpenAfterThreeAndCloseAfterTwo(t *testing.T) {
	ctx := context.Background()
	b, p, _ := offlineBreaker(t)
	require.False(t, b.Open(ctx))
	p.healthy.Store(false)
	b.ProbeOnce(ctx)
	b.ProbeOnce(ctx)
	b.forgetCache()
	require.False(t, b.Open(ctx), "2 unhealthy probes: still closed")
	b.ProbeOnce(ctx)
	b.forgetCache()
	require.True(t, b.Open(ctx), "3 unhealthy probes: open (Redis down: this process's view)")
	require.EqualValues(t, 1, breakerOpenGauge.Load())
	p.healthy.Store(true)
	b.ProbeOnce(ctx)
	b.forgetCache()
	require.True(t, b.Open(ctx), "1 healthy probe: still open")
	b.ProbeOnce(ctx)
	b.forgetCache()
	require.False(t, b.Open(ctx), "2 healthy probes: closed")
	require.EqualValues(t, 0, breakerOpenGauge.Load())
	// an unhealthy probe between healthy ones restarts the count
	p.healthy.Store(false)
	b.ProbeOnce(ctx)
	b.ProbeOnce(ctx)
	p.healthy.Store(true)
	b.ProbeOnce(ctx)
	p.healthy.Store(false)
	b.ProbeOnce(ctx)
	b.forgetCache()
	require.False(t, b.Open(ctx), "never 3 unhealthy in a row")
}

func TestBreakerPassiveCalls(t *testing.T) {
	ctx := context.Background()
	b, _, now := offlineBreaker(t)
	for range BreakerOpenCalls - 1 {
		b.Observe(ctx, false)
	}
	b.forgetCache()
	require.False(t, b.Open(ctx))
	b.Observe(ctx, true) // one answered call resets the run
	for range BreakerOpenCalls - 1 {
		b.Observe(ctx, false)
	}
	b.forgetCache()
	require.False(t, b.Open(ctx))
	// spread over more than the window: the run starts again
	*now = now.Add(BreakerCallWindow + time.Second)
	b.Observe(ctx, false)
	b.forgetCache()
	require.False(t, b.Open(ctx))
	for range BreakerOpenCalls - 1 {
		b.Observe(ctx, false)
	}
	b.forgetCache()
	require.True(t, b.Open(ctx), "20 unanswered calls within 30 s")
}

func TestBreakerNilIsClosed(t *testing.T) {
	var b *TurnstileBreaker
	require.False(t, b.Open(context.Background()))
	b.Observe(context.Background(), false)
	b.ProbeOnce(context.Background())
	b.stop()
	var f *FlagRecorder
	require.Nil(t, f.Breaker())
}
