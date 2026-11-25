//go:build int

package ratelimit

import (
	"bytes"
	"context"
	"encoding/json"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strconv"
	"sync"
	"testing"
	"time"

	"github.com/redis/go-redis/v9"
	"github.com/stretchr/testify/require"

	"github.com/dticket/backend/internal/testkit"
)

// syncBuf is a goroutine-safe log sink.
type syncBuf struct {
	mu sync.Mutex
	b  bytes.Buffer
}

func (s *syncBuf) Write(p []byte) (int, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.b.Write(p)
}

func (s *syncBuf) String() string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.b.String()
}

func client(t *testing.T, url string) *redis.Client {
	t.Helper()
	opt, err := redis.ParseURL(url)
	require.NoError(t, err)
	opt.MaxRetries = -1
	opt.DialTimeout = 200 * time.Millisecond
	rdb := redis.NewClient(opt)
	t.Cleanup(func() { _ = rdb.Close() })
	return rdb
}

func serve(l *Limiter, lim Limit) http.Handler {
	ok := http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(http.StatusNoContent) })
	return l.Middleware(lim, func(r *http.Request) string { return r.Header.Get("X-Who") })(ok)
}

func hit(h http.Handler, who string) *httptest.ResponseRecorder {
	req := httptest.NewRequest(http.MethodGet, "/x", nil)
	req.Header.Set("X-Who", who)
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	return rec
}

func TestTokenBucket(t *testing.T) {
	rdb := client(t, testkit.StartRedis(t))
	l := New(rdb, nil)
	ctx := context.Background()

	t.Run("burst then refused with the wait until the next token", func(t *testing.T) {
		lim := Limit{Name: "t1", Rate: 2, Burst: 2}
		for i := 0; i < 2; i++ {
			ok, _ := l.Allow(ctx, lim, "a")
			require.True(t, ok, "request %d", i+1)
		}
		ok, wait := l.Allow(ctx, lim, "a")
		require.False(t, ok)
		require.Greater(t, wait, time.Duration(0))
		require.LessOrEqual(t, wait, 500*time.Millisecond)
		// another key has its own bucket
		ok, _ = l.Allow(ctx, lim, "b")
		require.True(t, ok)
		// refill
		time.Sleep(wait + 50*time.Millisecond)
		ok, _ = l.Allow(ctx, lim, "a")
		require.True(t, ok)
	})

	t.Run("per-minute limit: 10 then 429 RATE_LIMITED with Retry-After", func(t *testing.T) {
		h := serve(l, Limit{Name: "t2", Rate: 10.0 / 60, Burst: 10})
		for i := 0; i < 10; i++ {
			require.Equal(t, 204, hit(h, "c").Code, "request %d", i+1)
		}
		r := hit(h, "c")
		require.Equal(t, 429, r.Code)
		var body struct{ Error struct{ Code string } }
		require.NoError(t, json.Unmarshal(r.Body.Bytes(), &body))
		require.Equal(t, "RATE_LIMITED", body.Error.Code)
		ra, err := strconv.Atoi(r.Header().Get("Retry-After"))
		require.NoError(t, err)
		require.GreaterOrEqual(t, ra, 1)
		require.LessOrEqual(t, ra, 6) // one token every 6 s
		// no key (anonymous): not limited here (auth runs first)
		require.Equal(t, 204, hit(h, "").Code)
	})

	t.Run("the key expires once the bucket is full again", func(t *testing.T) {
		lim := Limit{Name: "t3", Rate: 2, Burst: 2}
		ok, _ := l.Allow(ctx, lim, "e")
		require.True(t, ok)
		ttl, err := rdb.PTTL(ctx, "rl:t3:e").Result()
		require.NoError(t, err)
		require.Greater(t, ttl, time.Duration(0))
		require.LessOrEqual(t, ttl, 3*time.Second)
	})
}

func TestRateLimitFailOpen(t *testing.T) {
	url, stop := testkit.StartRedisStoppable(t)
	rdb := client(t, url)
	var logs syncBuf
	l := New(rdb, slog.New(slog.NewTextHandler(&logs, nil)))
	h := serve(l, Limit{Name: "fo", Rate: 1.0 / 60, Burst: 1})
	require.Equal(t, 204, hit(h, "a").Code)
	require.Equal(t, 429, hit(h, "a").Code)

	stop()
	before := FailOpen.Load()
	for i := 0; i < 3; i++ {
		start := time.Now()
		require.Equal(t, 204, hit(h, "a").Code, "Redis down: requests pass")
		require.Less(t, time.Since(start), time.Second, "fail-open is fast")
	}
	require.Equal(t, before+3, FailOpen.Load())
	require.Contains(t, logs.String(), "level=WARN")
	require.Contains(t, logs.String(), "rate limit unavailable")
}
