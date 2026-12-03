//go:build int

package apihealth

import (
	"context"
	"encoding/json"
	"errors"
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

// pod writes a pod report: total requests, err5xx of them 5xx, every one taking latencyMs.
func pod(t *testing.T, rdb redis.Cmdable, id string, ts time.Time, total, err5xx int64, latencyMs int) {
	t.Helper()
	podQ(t, rdb, "main", id, ts, total, err5xx, latencyMs)
}

// podQ is pod for queue qid's hash (wr:{qid}:apiHealth: the orders of that queue's admissions).
func podQ(t *testing.T, rdb redis.Cmdable, qid, id string, ts time.Time, total, err5xx int64, latencyMs int) {
	t.Helper()
	r := NewRecorder(func() time.Time { return ts })
	for i := int64(0); i < total; i++ {
		st := 201
		if i < err5xx {
			st = 500
		}
		r.Record(st, ms(latencyMs))
	}
	s := r.Snapshot()
	b, err := json.Marshal(podReport{Ts: ts.UnixMilli(), Total: s.Total, Err5xx: s.Err5xx, Hist: s.Hist[:]})
	require.NoError(t, err)
	require.NoError(t, rdb.HSet(bg, core.NewKeys(qid).ApiHealth, id, string(b)).Err())
}

func read(t *testing.T, r *Reader) *core.Health {
	t.Helper()
	h, err := r.Read(bg)
	require.NoError(t, err)
	return h
}

// readsEvery: the controller reads every 5 s (brake evaluation); n reads, the clock advancing 5 s before each.
func readsEvery(t *testing.T, c *clock, r *Reader, n int) *core.Health {
	t.Helper()
	var h *core.Health
	for range n {
		c.add(5 * time.Second)
		h = read(t, r)
	}
	return h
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
	require.Len(t, got.Hist, len(boundsMs)+1)
	var n int64
	for _, x := range got.Hist {
		n += x
	}
	require.EqualValues(t, 10, n, "the latency histogram, not a per-pod p95, so the controller can pool pods")
	ttl, err := rdb.PTTL(bg, "wr:main:apiHealth").Result()
	require.NoError(t, err)
	require.Greater(t, ttl, time.Minute, "the hash expires when no api publishes any more")
}

func TestReaderAggregatesPods(t *testing.T) {
	rdb := client(t)
	c := newClock()
	r := NewReader(ReaderOptions{Redis: rdb, Now: c.now})

	// no api has ever published (a stack without an api): no data, the brake holds (§6.4)
	require.Nil(t, read(t, r))

	// two live pods: 5xx pooled over all their requests
	pod(t, rdb, "a", c.now().Add(-time.Second), 100, 0, 30)
	pod(t, rdb, "b", c.now(), 100, 6, 30)
	// a pod gone for longer than DeadAfter is left out (scaled down / replaced)
	pod(t, rdb, "gone", c.now().Add(-20*time.Second), 100, 100, 9_000)
	h := read(t, r)
	require.InDelta(t, 3.0, h.Api5xxPct, 1e-9)
	require.LessOrEqual(t, h.HoldP95Ms, 50.0)
	require.Equal(t, c.now().UnixMilli(), h.Ts)

	// idle pods (no orders) are healthy, not unknown
	require.NoError(t, rdb.Del(bg, "wr:main:apiHealth").Err())
	pod(t, rdb, "a", c.now(), 0, 0, 0)
	require.Equal(t, &core.Health{Ts: c.now().UnixMilli()}, read(t, r))
}

// I2: one 5xx or one slow request in a quiet minute must not brake the sale. GO-API-124 F1: the rate needs
// MinSample (20) requests; there is no absolute error count any more (5 errors used to be enough).
func TestReaderMinimumSample(t *testing.T) {
	rdb := client(t)
	c := newClock()
	r := NewReader(ReaderOptions{Redis: rdb, Now: c.now})

	// 19 checkouts, 5 failed: below the 20-request floor → no rate, but not healthy either: hold (nil), so a
	// low-traffic broken checkout is not released
	pod(t, rdb, "a", c.now(), 19, 5, 30)
	require.Nil(t, read(t, r))
	// below the floor without errors: healthy
	pod(t, rdb, "a", c.now(), 19, 0, 30)
	require.Equal(t, &core.Health{Ts: c.now().UnixMilli()}, read(t, r))

	// at the floor the rate counts: 20 requests, 5 errors = 25 %
	pod(t, rdb, "a", c.now(), 20, 5, 30)
	require.InDelta(t, 25.0, read(t, r).Api5xxPct, 1e-9)

	// p95 below the floor (19 requests, all slow) does not count
	require.NoError(t, rdb.Del(bg, "wr:main:apiHealth").Err())
	pod(t, rdb, "a", c.now(), 19, 0, 900)
	require.Zero(t, read(t, r).HoldP95Ms)

	// p95 is pooled by request count: a pod with 2 requests (one slow) does not dominate 100 fast ones
	require.NoError(t, rdb.Del(bg, "wr:main:apiHealth").Err())
	pod(t, rdb, "small", c.now(), 2, 0, 900)
	pod(t, rdb, "big", c.now(), 100, 0, 30)
	require.LessOrEqual(t, read(t, r).HoldP95Ms, 50.0)

	// enough slow requests fleet-wide: p95 slow
	pod(t, rdb, "small", c.now(), 30, 0, 900)
	pod(t, rdb, "big", c.now(), 30, 0, 900)
	require.Greater(t, read(t, r).HoldP95Ms, 500.0)
}

// GO-API-124 F1: an event queue's brake reads the orders of its own admissions (wr:{qid}:apiHealth); the api's
// liveness (a global failure) still comes from the main hash every pod beats into.
func TestReaderPerQueue(t *testing.T) {
	rdb := client(t)
	c := newClock()
	ra := NewReader(ReaderOptions{Redis: rdb, Qid: "evA", Now: c.now})
	rb := NewReader(ReaderOptions{Redis: rdb, Qid: "evB", Now: c.now})
	rm := NewReader(ReaderOptions{Redis: rdb, Now: c.now})
	pod(t, rdb, "p1", c.now(), 100, 0, 30)          // main: ungated orders, healthy
	podQ(t, rdb, "evA", "p1", c.now(), 100, 60, 30) // event A's checkout failing
	podQ(t, rdb, "evB", "p1", c.now(), 100, 0, 30)  // event B fine
	require.InDelta(t, 60.0, read(t, ra).Api5xxPct, 1e-9)
	require.EqualValues(t, 0, read(t, rb).Api5xxPct, "A's errors do not brake B")
	require.EqualValues(t, 0, read(t, rm).Api5xxPct, "nor main")

	// a queue without orders yet, while the api beats: healthy
	rc := NewReader(ReaderOptions{Redis: rdb, Qid: "evC", Now: c.now})
	require.Equal(t, &core.Health{Ts: c.now().UnixMilli()}, read(t, rc))
	// B's last report ages out (no order of B in a while): healthy on the main heartbeat, not stale
	c.add(15 * time.Second)
	pod(t, rdb, "p1", c.now(), 100, 0, 30)
	require.Equal(t, &core.Health{Ts: c.now().UnixMilli()}, read(t, rb))
}

// the api dead is global: every queue's reader sees it, from the main heartbeat.
func TestReaderPerQueueApiDead(t *testing.T) {
	rdb := client(t)
	c := newClock()
	r := NewReader(ReaderOptions{Redis: rdb, Qid: "evA", Now: c.now})
	read(t, r)
	readsEvery(t, c, r, 2)
	pod(t, rdb, "p1", c.now(), 50, 0, 30)
	require.NotNil(t, read(t, r))
	readsEvery(t, c, r, 2)
	h := readsEvery(t, c, r, 1)
	require.True(t, h.Down)
	require.EqualValues(t, 100, h.Api5xxPct)
}

func TestPublisherWritesEachQueuesReport(t *testing.T) {
	rdb := client(t)
	c := newClock()
	rec := NewRecorder(c.now)
	rec.RecordFor("evA", 500, ms(40))
	rec.RecordFor("evA", 201, ms(40))
	p := NewPublisher(PublisherOptions{Redis: rdb, Recorder: rec, PodID: "api-1", Now: c.now})
	require.NoError(t, p.PublishOnce(bg))
	var got podReport
	raw, err := rdb.HGet(bg, "wr:evA:apiHealth", "api-1").Result()
	require.NoError(t, err)
	require.NoError(t, json.Unmarshal([]byte(raw), &got))
	require.EqualValues(t, 2, got.Total)
	require.EqualValues(t, 1, got.Err5xx)
	// main always beats (liveness), even without an ungated order
	raw, err = rdb.HGet(bg, "wr:main:apiHealth", "api-1").Result()
	require.NoError(t, err)
	require.NoError(t, json.Unmarshal([]byte(raw), &got))
	require.EqualValues(t, 0, got.Total)
	ttl, err := rdb.PTTL(bg, "wr:evA:apiHealth").Result()
	require.NoError(t, err)
	require.Greater(t, ttl, time.Minute)
}

// TestReaderApiDead (chaos CH-09): every api pod stopped publishing for DeadAfter while the controller
// reads Redis normally → checkout is down: api5xxPct 100 with a fresh ts, so the brake goes to 0.
func TestReaderApiDead(t *testing.T) {
	rdb := client(t)
	c := newClock()
	r := NewReader(ReaderOptions{Redis: rdb, Now: c.now})
	read(t, r)
	readsEvery(t, c, r, 2) // reads have run for 10 s
	pod(t, rdb, "a", c.now(), 50, 0, 30)
	pod(t, rdb, "b", c.now(), 50, 0, 30)
	require.EqualValues(t, 0, read(t, r).Api5xxPct)

	require.EqualValues(t, 0, readsEvery(t, c, r, 1).Api5xxPct, "silent 5 s")
	require.EqualValues(t, 0, readsEvery(t, c, r, 1).Api5xxPct, "silent 10 s: still live")
	require.Equal(t, &core.Health{Api5xxPct: 100, Down: true, Ts: c.now().Add(5 * time.Second).UnixMilli()}, readsEvery(t, c, r, 1),
		"silent 15 s: dead")

	// the api comes back: healthy again at once (the brake then waits its 60 s, §6.4)
	pod(t, rdb, "a", c.now(), 0, 0, 0)
	require.EqualValues(t, 0, read(t, r).Api5xxPct)
}

// I1: a Redis blip stops the api's publishes and the controller's reads alike. Silence counts only from
// the moment the controller can read Redis again, so an outage of any length is never "api dead" by itself.
func TestReaderRedisBlipIsNotSilence(t *testing.T) {
	rdb := client(t)
	c := newClock()
	fl := &flaky{Cmdable: rdb}
	r := NewReader(ReaderOptions{Redis: fl, Now: c.now})
	read(t, r)
	readsEvery(t, c, r, 2)
	pod(t, rdb, "a", c.now().Add(-500*time.Millisecond), 50, 0, 30) // last beat before the blip
	require.NotNil(t, read(t, r))

	// ~9 s blip: the read 5 s later fails, the next one (10 s) works before the api's first beat after it
	fl.fail = true
	c.add(5 * time.Second)
	_, err := r.Read(bg)
	require.Error(t, err)
	fl.fail = false
	require.Nil(t, readsEvery(t, c, r, 1), "the api's last beat is 10.5 s old, but Redis was unreadable: hold")

	// same with a skipped read (the tick itself failed, so no Read call at all): 10 s between two reads
	pod(t, rdb, "a", c.now().Add(-500*time.Millisecond), 50, 0, 30)
	require.NotNil(t, readsEvery(t, c, r, 1))
	c.add(5 * time.Second) // no read here
	require.Nil(t, readsEvery(t, c, r, 1))

	// once Redis is readable, a real silence still becomes "dead" after DeadAfter of good reads
	require.Nil(t, readsEvery(t, c, r, 1))
	require.Nil(t, readsEvery(t, c, r, 1))
	require.EqualValues(t, 100, readsEvery(t, c, r, 1).Api5xxPct)
}

// flaky fails HGETALL while fail is set (Redis unreachable from the controller).
type flaky struct {
	redis.Cmdable
	fail bool
}

func (f *flaky) HGetAll(ctx context.Context, key string) *redis.MapStringStringCmd {
	if f.fail {
		return redis.NewMapStringStringResult(nil, errors.New("dial tcp: connection refused"))
	}
	return f.Cmdable.HGetAll(ctx, key)
}

// Redis lost the hash (FLUSHALL) while the api is fine: it republishes within a second, so no false
// alarm; but if nothing comes back for DeadAfter after the last beat this reader saw, the api is dead.
func TestReaderHashLost(t *testing.T) {
	rdb := client(t)
	c := newClock()
	r := NewReader(ReaderOptions{Redis: rdb, Now: c.now})
	read(t, r)
	readsEvery(t, c, r, 2)
	pod(t, rdb, "a", c.now(), 1, 0, 30)
	read(t, r)
	require.NoError(t, rdb.FlushAll(bg).Err())
	require.Nil(t, readsEvery(t, c, r, 1), "no data yet: hold")
	require.Nil(t, readsEvery(t, c, r, 1))
	require.EqualValues(t, 100, readsEvery(t, c, r, 1).Api5xxPct)
}

// A new leader (no read before) cannot trust the pods' ts yet: it gives the api DeadAfter of its own reads
// to beat, then a silent api is dead (the dead pods' last reports are still in the hash).
func TestReaderNewLeaderGrace(t *testing.T) {
	rdb := client(t)
	c := newClock()
	pod(t, rdb, "a", c.now().Add(-time.Minute), 1, 0, 30)
	r := NewReader(ReaderOptions{Redis: rdb, Now: c.now})
	require.Nil(t, read(t, r), "new leader: grace")
	require.Nil(t, readsEvery(t, c, r, 1))
	require.Nil(t, readsEvery(t, c, r, 1))
	require.EqualValues(t, 100, readsEvery(t, c, r, 1).Api5xxPct)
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
