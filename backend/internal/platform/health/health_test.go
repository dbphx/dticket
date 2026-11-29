package health

import (
	"context"
	"encoding/json"
	"errors"
	"net"
	"net/http/httptest"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	"google.golang.org/grpc"
	"google.golang.org/grpc/credentials/insecure"
	healthpb "google.golang.org/grpc/health/grpc_health_v1"

	"github.com/dticket/backend/internal/platform/grpcx"
)

// /readyz answers 503 naming the failing check (an error or a check past its timeout), 200 when every
// check passes; /healthz stays 200; grpc.health.v1 follows the same readiness.
func TestReadinessFailsOnCheck(t *testing.T) {
	pgErr := errors.New("connection refused")
	var pgDown atomic.Bool
	pgDown.Store(true)
	reg := New(
		Ping("postgres", func(context.Context) error {
			if pgDown.Load() {
				return pgErr
			}
			return nil
		}),
		Ping("redis", func(context.Context) error { return nil }),
	)

	rec := httptest.NewRecorder()
	reg.Readiness().ServeHTTP(rec, httptest.NewRequest("GET", "/readyz", nil))
	require.Equal(t, 503, rec.Code)
	var body struct {
		Status string
		Checks map[string]string
	}
	require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &body))
	require.Equal(t, "unready", body.Status)
	require.Equal(t, "connection refused", body.Checks["postgres"])
	require.Equal(t, "ok", body.Checks["redis"])

	rec = httptest.NewRecorder()
	reg.Liveness().ServeHTTP(rec, httptest.NewRequest("GET", "/healthz", nil))
	require.Equal(t, 200, rec.Code, "liveness ignores dependencies")
	require.JSONEq(t, `{"status":"ok"}`, rec.Body.String())

	// grpc.health.v1 follows readiness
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
	require.Equal(t, healthpb.HealthCheckResponse_NOT_SERVING, r.GetStatus())

	pgDown.Store(false)
	rec = httptest.NewRecorder()
	reg.Readiness().ServeHTTP(rec, httptest.NewRequest("GET", "/readyz", nil))
	require.Equal(t, 200, rec.Code)
	require.JSONEq(t, `{"status":"ready","checks":{"postgres":"ok","redis":"ok"}}`, rec.Body.String())
	r, err = hc.Check(ctx, &healthpb.HealthCheckRequest{})
	require.NoError(t, err)
	require.Equal(t, healthpb.HealthCheckResponse_SERVING, r.GetStatus())

	// a hanging check fails at its timeout instead of hanging the probe
	slow := New(Check{Name: "slow", Timeout: 50 * time.Millisecond, Fn: func(ctx context.Context) error {
		<-ctx.Done()
		return ctx.Err()
	}})
	start := time.Now()
	rec = httptest.NewRecorder()
	slow.Readiness().ServeHTTP(rec, httptest.NewRequest("GET", "/readyz", nil))
	require.Equal(t, 503, rec.Code)
	require.Less(t, time.Since(start), time.Second)
	require.Contains(t, rec.Body.String(), "deadline exceeded")
}
