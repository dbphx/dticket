package health

import (
	"bytes"
	"context"
	"errors"
	"log/slog"
	"net"
	"net/http/httptest"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	"google.golang.org/grpc"
	"google.golang.org/grpc/credentials/insecure"
	healthpb "google.golang.org/grpc/health/grpc_health_v1"

	"github.com/dticket/backend/internal/platform/grpcx"
)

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

func probe(t *testing.T, r *Registry) (int, string) {
	t.Helper()
	rec := httptest.NewRecorder()
	r.Readiness().ServeHTTP(rec, httptest.NewRequest("GET", "/readyz", nil))
	return rec.Code, rec.Body.String()
}

// A fatal check makes /readyz 503 "fail <name>" only after FailThreshold consecutive failures (one
// success resets); an optional check is logged, never fatal; no error text in the body; /healthz stays
// 200; grpc.health.v1 Check follows the same readiness.
func TestReadinessFailsOnCheck(t *testing.T) {
	var logs syncBuf
	var pgDown, redisDown atomic.Bool
	reg := New(
		Ping("postgres", func(context.Context) error {
			if pgDown.Load() {
				return errors.New("dial tcp 10.0.0.7:5432: connection refused")
			}
			return nil
		}),
		Optional("redis", func(context.Context) error {
			if redisDown.Load() {
				return errors.New("redis: i/o timeout")
			}
			return nil
		}),
	).WithLog(slog.New(slog.NewJSONHandler(&logs, nil)))

	code, body := probe(t, reg)
	require.Equal(t, 200, code)
	require.Equal(t, "ok\n", body)

	// Redis down: reported (logged), still ready
	redisDown.Store(true)
	for i := 0; i < FailThreshold+2; i++ {
		code, body = probe(t, reg)
		require.Equal(t, 200, code, "an optional check is never fatal")
	}
	require.Contains(t, logs.String(), "redis: i/o timeout")
	require.Contains(t, logs.String(), `"optional":true`)

	// PG down: ready for the first FailThreshold-1 probes, then 503
	pgDown.Store(true)
	for i := 1; i < FailThreshold; i++ {
		code, _ = probe(t, reg)
		require.Equal(t, 200, code, "probe %d: hysteresis", i)
	}
	code, body = probe(t, reg)
	require.Equal(t, 503, code)
	require.Equal(t, "fail postgres\n", body, "the check name only")
	require.NotContains(t, body, "10.0.0.7")
	require.Contains(t, logs.String(), "connection refused", "the error text goes to the log")

	// one success resets the count
	pgDown.Store(false)
	code, _ = probe(t, reg)
	require.Equal(t, 200, code)
	pgDown.Store(true)
	code, _ = probe(t, reg)
	require.Equal(t, 200, code, "the count starts over")

	rec := httptest.NewRecorder()
	reg.Liveness().ServeHTTP(rec, httptest.NewRequest("GET", "/healthz", nil))
	require.Equal(t, 200, rec.Code, "liveness ignores dependencies")
	require.JSONEq(t, `{"status":"ok"}`, rec.Body.String())

	// grpc.health.v1 Check follows the same readiness (PG still down: 2 more failures reach the threshold)
	s := grpcx.NewServer(grpcx.ServerOptions{Name: "t", Dev: true})
	reg.GRPC(s)
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	require.NoError(t, err)
	go func() { _ = s.Serve(ln) }()
	defer s.Stop()
	cc, err := grpc.NewClient(ln.Addr().String(), grpc.WithTransportCredentials(insecure.NewCredentials()))
	require.NoError(t, err)
	defer cc.Close()
	hc := healthpb.NewHealthClient(cc)
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	r, err := hc.Check(ctx, &healthpb.HealthCheckRequest{})
	require.NoError(t, err)
	require.Equal(t, healthpb.HealthCheckResponse_SERVING, r.GetStatus())
	r, err = hc.Check(ctx, &healthpb.HealthCheckRequest{})
	require.NoError(t, err)
	require.Equal(t, healthpb.HealthCheckResponse_NOT_SERVING, r.GetStatus())
	pgDown.Store(false)
	r, err = hc.Check(ctx, &healthpb.HealthCheckRequest{})
	require.NoError(t, err)
	require.Equal(t, healthpb.HealthCheckResponse_SERVING, r.GetStatus())

	// a hanging check fails at its timeout instead of hanging the probe
	slow := New(Check{Name: "slow", Timeout: 50 * time.Millisecond, Fn: func(ctx context.Context) error {
		<-ctx.Done()
		return ctx.Err()
	}}).WithLog(slog.New(slog.NewJSONHandler(&logs, nil)))
	start := time.Now()
	for i := 0; i < FailThreshold; i++ {
		code, body = probe(t, slow)
	}
	require.Equal(t, 503, code)
	require.Equal(t, "fail slow\n", body)
	require.Less(t, time.Since(start), time.Second)
}

// The internal handler serves /healthz, /readyz and /metrics.
func TestInternalHandler(t *testing.T) {
	h := InternalHandler(nil)
	for path, want := range map[string]int{"/healthz": 200, "/readyz": 200, "/metrics": 200, "/v1/events": 404} {
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, httptest.NewRequest("GET", path, nil))
		require.Equal(t, want, rec.Code, path)
	}
}
