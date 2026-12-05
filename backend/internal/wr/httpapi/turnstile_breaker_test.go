package httpapi

import (
	"context"
	"log/slog"
	"strconv"
	"sync/atomic"
	"testing"
	"time"

	"github.com/redis/go-redis/v9"
	"github.com/stretchr/testify/require"

	"github.com/dticket/backend/internal/wr/adapters"
	"github.com/dticket/backend/internal/wr/core"
)

type fakeProber struct {
	healthy atomic.Bool
	calls   atomic.Int64
}

func (p *fakeProber) Probe(context.Context) bool { p.calls.Add(1); return p.healthy.Load() }

// a breaker whose Redis is unreachable: decisions rest on this process's own vote (the fallback)
func offlineBreaker(t *testing.T) (*TurnstileBreaker, *fakeProber, *time.Time) {
	t.Helper()
	rdb := redis.NewClient(&redis.Options{Addr: "127.0.0.1:1", DialTimeout: 20 * time.Millisecond, MaxRetries: -1})
	t.Cleanup(func() { _ = rdb.Close() })
	p := &fakeProber{}
	p.healthy.Store(true)
	b := newTurnstileBreaker(rdb, adapters.MockTurnstileVerifier{}, "t", slog.New(slog.DiscardHandler))
	b.prober = p
	now := time.Date(2026, 12, 4, 10, 0, 0, 0, time.UTC)
	b.now = func() time.Time { return now }
	return b, p, &now
}

func (b *TurnstileBreaker) forgetCache() {
	b.mu.Lock()
	b.cachedAt = time.Time{}
	b.mu.Unlock()
}

// Review N1: only probes vote; 3 unhealthy in a row → unhealthy, 2 healthy in a row → healthy again.
func TestBreakerProbesVote(t *testing.T) {
	ctx := context.Background()
	b, p, _ := offlineBreaker(t)
	require.False(t, b.Open(ctx))
	p.healthy.Store(false)
	b.ProbeOnce(ctx)
	b.ProbeOnce(ctx)
	require.False(t, b.LocalUnhealthy())
	b.ProbeOnce(ctx)
	require.True(t, b.LocalUnhealthy())
	require.EqualValues(t, 1, localUnhealthyGauge.Load(), "per-pod gauge: a sick replica is visible")
	b.forgetCache()
	require.True(t, b.Open(ctx), "Redis down: this process's own vote")
	p.healthy.Store(true)
	b.ProbeOnce(ctx)
	require.True(t, b.LocalUnhealthy(), "1 healthy probe: the vote stays")
	b.ProbeOnce(ctx)
	require.False(t, b.LocalUnhealthy())
	require.EqualValues(t, 0, localUnhealthyGauge.Load())
	b.forgetCache()
	require.False(t, b.Open(ctx))
}

// Review N1: unanswered real calls (whatever drives them: 429 floods, internal-error, our own deadline) never
// change a vote; they only ask for a probe, at most one per BreakerTriggerGap.
func TestBreakerPassiveNeverOpens(t *testing.T) {
	ctx := context.Background()
	b, _, now := offlineBreaker(t)
	for range 10_000 {
		b.Observe(ctx, false)
	}
	require.False(t, b.LocalUnhealthy())
	b.forgetCache()
	require.False(t, b.Open(ctx))
	require.Len(t, b.trigger, 1, "one triggered probe for the whole burst")
	<-b.trigger
	b.Observe(ctx, false)
	require.Empty(t, b.trigger, "inside the gap: no second trigger")
	*now = now.Add(BreakerTriggerGap)
	b.Observe(ctx, false)
	require.Len(t, b.trigger, 1, "after the gap: one more")
	<-b.trigger
	b.Observe(ctx, true)
	require.Empty(t, b.trigger, "an answered call triggers nothing")
}

// Review N2: global open = ≥ 2 unhealthy and a strict majority of live voters; a single live voter decides alone;
// stale votes are absent.
func TestGlobalOpenVotes(t *testing.T) {
	now := time.Date(2026, 12, 4, 10, 0, 0, 0, time.UTC)
	v := func(state string, age time.Duration) string {
		return state + ":" + strconv.FormatInt(now.Add(-age).UnixMilli(), 10)
	}
	fresh, stale := time.Second, BreakerVoteTTL+time.Second
	for _, c := range []struct {
		name  string
		votes map[string]string
		open  bool
	}{
		{"none", map[string]string{}, false},
		{"1 of 1 unhealthy", map[string]string{"a": v("u", fresh)}, true},
		{"1 of 1 healthy", map[string]string{"a": v("h", fresh)}, false},
		{"one sick replica of 3", map[string]string{"a": v("u", fresh), "b": v("h", fresh), "c": v("h", fresh)}, false},
		{"one sick replica of 2", map[string]string{"a": v("u", fresh), "b": v("h", fresh)}, false},
		{"2 of 3", map[string]string{"a": v("u", fresh), "b": v("u", fresh), "c": v("h", fresh)}, true},
		{"2 of 4: no strict majority", map[string]string{"a": v("u", fresh), "b": v("u", fresh), "c": v("h", fresh), "d": v("h", fresh)}, false},
		{"2 of 2", map[string]string{"a": v("u", fresh), "b": v("u", fresh)}, true},
		{"stale healthy votes ignored: 2 of 2 live", map[string]string{"a": v("u", fresh), "b": v("u", fresh), "c": v("h", stale), "d": v("h", stale)}, true},
		{"stale unhealthy ignored", map[string]string{"a": v("u", stale), "b": v("u", stale), "c": v("h", fresh)}, false},
		{"junk ignored", map[string]string{"a": "u", "b": "u:x", "c": v("h", fresh)}, false},
	} {
		require.Equal(t, c.open, GlobalOpen(c.votes, now), c.name)
	}
}

// Review N1: in-flight siteverify calls are capped per process.
func TestBreakerConcurrencyCap(t *testing.T) {
	b, _, _ := offlineBreaker(t)
	for range TurnstileMaxInFlight {
		require.True(t, b.tryAcquire())
	}
	require.False(t, b.tryAcquire(), "over the cap: shed")
	b.release()
	require.True(t, b.tryAcquire())
}

func TestBreakerNilIsClosed(t *testing.T) {
	var b *TurnstileBreaker
	require.False(t, b.Open(context.Background()))
	require.False(t, b.LocalUnhealthy())
	require.True(t, b.tryAcquire())
	b.release()
	b.Observe(context.Background(), false)
	b.ProbeOnce(context.Background())
	b.stop()
	var f *FlagRecorder
	require.Nil(t, f.Breaker())
	require.ErrorIs(t, f.MarkUnverified(context.Background(), core.NewKeys("main"), "sid", "cid"), errNoUnverifiedMarker)
	// review minor: a recorder without a session id has nowhere to keep the marker: the join is refused
	rec := &FlagRecorder{}
	require.ErrorIs(t, rec.MarkUnverified(context.Background(), core.NewKeys("main"), "", "cid"), errNoUnverifiedMarker)
}
