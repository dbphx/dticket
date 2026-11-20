//go:build int

package apihealth

import (
	"context"
	"encoding/json"
	"testing"
	"time"

	"github.com/redis/go-redis/v9"
	"github.com/stretchr/testify/require"

	"github.com/dticket/backend/internal/testkit"
	"github.com/dticket/backend/internal/wr/core"
)

var bg = context.Background()

func client(t *testing.T) *redis.Client {
	t.Helper()
	opt, err := redis.ParseURL(testkit.StartRedis(t))
	require.NoError(t, err)
	rdb := redis.NewClient(opt)
	t.Cleanup(func() { _ = rdb.Close() })
	return rdb
}

func pod(t *testing.T, rdb *redis.Client, id string, ts time.Time, total, err5xx int64, p95 float64) {
	t.Helper()
	b, err := json.Marshal(podReport{Ts: ts.UnixMilli(), Total: total, Err5xx: err5xx, P95Ms: p95})
	require.NoError(t, err)
	require.NoError(t, rdb.HSet(bg, core.NewKeys("main").ApiHealth, id, string(b)).Err())
}

func TestPublisherWritesThePodReport(t *testing.T) {
	rdb := client(t)
	c := newClock()
	rec := NewRecorder(c.now)
	record(rec, 201, 9, 40)
	record(rec, 500, 1, 40)
	p := NewPublisher(PublisherOptions{Redis: rdb, Recorder: rec, PodID: "api-1", Now: c.now})
	require.NoError(t, p.PublishOnce(bg))
	raw, err := rdb.HGet(bg, "wr:main:apiHealth", "api-1").Result()
	require.NoError(t, err)
	var got podReport
	require.NoError(t, json.Unmarshal([]byte(raw), &got))
	require.Equal(t, c.now().UnixMilli(), got.Ts)
	require.EqualValues(t, 10, got.Total)
	require.EqualValues(t, 1, got.Err5xx)
	ttl, err := rdb.PTTL(bg, "wr:main:apiHealth").Result()
	require.NoError(t, err)
	require.Greater(t, ttl, time.Minute, "the hash expires when no api publishes any more")
}

func TestReaderAggregatesPods(t *testing.T) {
	rdb := client(t)
	c := newClock()
	r := NewReader(ReaderOptions{Redis: rdb, Now: c.now})

	// no api has ever published (a stack without an api): no data, the brake holds (§6.4)
	h, err := r.Read(bg)
	require.NoError(t, err)
	require.Nil(t, h)

	// two live pods: 5xx is pooled over all order requests; p95 is the worst pod's
	pod(t, rdb, "a", c.now().Add(-time.Second), 100, 0, 120)
	pod(t, rdb, "b", c.now(), 100, 6, 640)
	// a pod gone for longer than DeadAfter is left out (scaled down / replaced)
	pod(t, rdb, "gone", c.now().Add(-20*time.Second), 10, 10, 9_000)
	h, err = r.Read(bg)
	require.NoError(t, err)
	require.Equal(t, &core.Health{Api5xxPct: 3, HoldP95Ms: 640, Ts: c.now().UnixMilli()}, h)

	// idle pods (no orders) are healthy, not unknown
	require.NoError(t, rdb.Del(bg, "wr:main:apiHealth").Err())
	pod(t, rdb, "a", c.now(), 0, 0, 0)
	h, err = r.Read(bg)
	require.NoError(t, err)
	require.Equal(t, &core.Health{Ts: c.now().UnixMilli()}, h)
}

// TestReaderApiDead (chaos CH-09): every api pod stopped publishing for DeadAfter → checkout is down:
// api5xxPct 100 with a fresh ts, so the brake goes to 0 (§6.4) instead of holding on stale data.
func TestReaderApiDead(t *testing.T) {
	rdb := client(t)
	c := newClock()
	r := NewReader(ReaderOptions{Redis: rdb, Now: c.now})
	pod(t, rdb, "a", c.now(), 50, 0, 30)
	pod(t, rdb, "b", c.now(), 50, 0, 30)
	h, err := r.Read(bg)
	require.NoError(t, err)
	require.EqualValues(t, 0, h.Api5xxPct)

	c.add(DefaultDeadAfter - time.Second)
	h, err = r.Read(bg)
	require.NoError(t, err)
	require.EqualValues(t, 0, h.Api5xxPct, "a missed beat or two is not death")

	c.add(2 * time.Second)
	h, err = r.Read(bg)
	require.NoError(t, err)
	require.Equal(t, &core.Health{Api5xxPct: 100, Ts: c.now().UnixMilli()}, h)

	// the api comes back: healthy again at once (the brake then waits its 60 s, §6.4)
	pod(t, rdb, "a", c.now(), 0, 0, 0)
	h, err = r.Read(bg)
	require.NoError(t, err)
	require.EqualValues(t, 0, h.Api5xxPct)
}

// Redis lost the hash (FLUSHALL) while the api is fine: it republishes within a second, so no false
// alarm; but if nothing comes back for DeadAfter after the last beat this reader saw, the api is dead.
func TestReaderHashLost(t *testing.T) {
	rdb := client(t)
	c := newClock()
	r := NewReader(ReaderOptions{Redis: rdb, Now: c.now})
	pod(t, rdb, "a", c.now(), 1, 0, 30)
	_, err := r.Read(bg)
	require.NoError(t, err)
	require.NoError(t, rdb.FlushAll(bg).Err())
	c.add(2 * time.Second)
	h, err := r.Read(bg)
	require.NoError(t, err)
	require.Nil(t, h, "no data yet: hold")
	c.add(DefaultDeadAfter)
	h, err = r.Read(bg)
	require.NoError(t, err)
	require.EqualValues(t, 100, h.Api5xxPct)
}

// A new leader (no read before) or a controller back from a Redis outage (no read for DeadAfter) cannot
// trust the pods' ts yet: the api could not publish either. It gives the api DeadAfter to beat, then a
// silent api is dead (the dead pods' last reports are still in the hash).
func TestReaderGraceAfterReadGap(t *testing.T) {
	rdb := client(t)
	c := newClock()
	pod(t, rdb, "a", c.now().Add(-time.Minute), 1, 0, 30)
	r := NewReader(ReaderOptions{Redis: rdb, Now: c.now})
	h, err := r.Read(bg)
	require.NoError(t, err)
	require.Nil(t, h, "new leader: grace")
	c.add(5 * time.Second)
	h, err = r.Read(bg)
	require.NoError(t, err)
	require.Nil(t, h)
	c.add(6 * time.Second)
	h, err = r.Read(bg)
	require.NoError(t, err)
	require.EqualValues(t, 100, h.Api5xxPct)

	// Redis paused 20 s: no reads, no publishes. The first read after it is a grace, not a death
	pod(t, rdb, "a", c.now(), 1, 0, 30)
	_, err = r.Read(bg)
	require.NoError(t, err)
	c.add(20 * time.Second)
	h, err = r.Read(bg)
	require.NoError(t, err)
	require.Nil(t, h)
	pod(t, rdb, "a", c.now(), 1, 0, 30) // the api's next beat
	c.add(5 * time.Second)
	h, err = r.Read(bg)
	require.NoError(t, err)
	require.EqualValues(t, 0, h.Api5xxPct)
}

func TestReaderPrunesOldPods(t *testing.T) {
	rdb := client(t)
	c := newClock()
	pod(t, rdb, "old", c.now().Add(-PruneAfter-time.Second), 1, 0, 30)
	pod(t, rdb, "live", c.now(), 1, 0, 30)
	_, err := NewReader(ReaderOptions{Redis: rdb, Now: c.now}).Read(bg)
	require.NoError(t, err)
	keys, err := rdb.HKeys(bg, "wr:main:apiHealth").Result()
	require.NoError(t, err)
	require.Equal(t, []string{"live"}, keys)
}
