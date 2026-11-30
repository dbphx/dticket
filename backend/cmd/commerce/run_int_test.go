//go:build int

package main

import (
	"context"
	"io"
	"log/slog"
	"net"
	"net/http"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/stretchr/testify/require"
	"google.golang.org/grpc/codes"
	healthpb "google.golang.org/grpc/health/grpc_health_v1"
	"google.golang.org/grpc/status"

	commercev1 "github.com/dticket/backend/gen/dticket/commerce/v1"
	"github.com/dticket/backend/internal/commerce/app"
	"github.com/dticket/backend/internal/platform/grpcx"
	"github.com/dticket/backend/internal/testkit"
)

// freeAddr is a free loopback host:port.
func freeAddr(t *testing.T) string {
	t.Helper()
	l, err := net.Listen("tcp", "127.0.0.1:0")
	require.NoError(t, err)
	a := l.Addr().String()
	require.NoError(t, l.Close())
	return a
}

// TestRunServesHealthAndGRPC: cmd/commerce on its own role and schema (svc_commerce, search_path commerce)
// serves its routes' /healthz, the internal /readyz, and its gRPC: grpc.health.v1 SERVING, and the sale and
// order services answering from commerce's tables (a sale command for a new event inserts its sale_event row,
// an unknown order is NOT_FOUND), the callers allowed by the allowlist (dev: the caller header).
func TestRunServesHealthAndGRPC(t *testing.T) {
	ctx := context.Background()
	base := testkit.StartPG(t)
	rurl := testkit.StartRedis(t)
	grpcAddr, internalAddr := freeAddr(t), freeAddr(t)
	cfg, err := app.LoadConfig(map[string]string{"COMMERCE_DATABASE_URL": testkit.ServiceURL(t, base, "commerce"), "REDIS_URL": rurl,
		"APP_ENV": "test", "API_GRPC_ADDR": grpcAddr, "API_INTERNAL_ADDR": internalAddr, "KAFKA_BROKERS": "127.0.0.1:1"})
	require.NoError(t, err)
	_, err = app.LoadConfig(map[string]string{"COMMERCE_DATABASE_URL": base, "APP_ENV": "test"})
	require.ErrorContains(t, err, `search_path "`+testkit.TestSearchPath+`", want "commerce"`)
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	require.NoError(t, err)
	rctx, cancel := context.WithCancel(ctx)
	done := make(chan error, 1)
	go func() { done <- app.Run(rctx, cfg, slog.New(slog.NewTextHandler(io.Discard, nil)), ln) }()
	t.Cleanup(func() {
		cancel()
		require.NoError(t, <-done)
	})

	get := func(url string) int {
		res, err := http.Get(url)
		if err != nil {
			return 0
		}
		_ = res.Body.Close()
		return res.StatusCode
	}
	require.Eventually(t, func() bool { return get("http://"+ln.Addr().String()+"/healthz") == 200 }, 10*time.Second, 50*time.Millisecond)
	require.Eventually(t, func() bool { return get("http://"+internalAddr+"/readyz") == 200 }, 10*time.Second, 50*time.Millisecond)

	dial := func(caller string) commercev1.SaleStateServiceClient {
		cc, err := grpcx.Dial(ctx, grpcAddr, grpcx.ClientOptions{Caller: caller})
		require.NoError(t, err)
		t.Cleanup(func() { _ = cc.Close() })
		cctx, ccancel := context.WithTimeout(ctx, 2*time.Second)
		defer ccancel()
		h, err := healthpb.NewHealthClient(cc).Check(cctx, &healthpb.HealthCheckRequest{})
		require.NoError(t, err)
		require.Equal(t, healthpb.HealthCheckResponse_SERVING, h.GetStatus())
		if caller == "notification" {
			_, err = commercev1.NewOrderQueryServiceClient(cc).GetOrderStatus(cctx, &commercev1.GetOrderStatusRequest{OrderId: uuid.NewString()})
			require.Equal(t, codes.NotFound, status.Code(err), "read from commerce.orders under svc_commerce")
		}
		return commercev1.NewSaleStateServiceClient(cc)
	}
	dial("notification")
	sale := dial("catalog")
	cctx, ccancel := context.WithTimeout(ctx, 6*time.Second)
	defer ccancel()
	ev := uuid.NewString()
	res, err := sale.StopSale(cctx, &commercev1.StopSaleRequest{EventId: ev})
	require.NoError(t, err)
	require.True(t, res.GetChanged())
	res, err = sale.StopSale(cctx, &commercev1.StopSaleRequest{EventId: ev})
	require.NoError(t, err)
	require.False(t, res.GetChanged(), "a repeat is a no-op")
	var stopped bool
	owner, err := pgx.Connect(ctx, base)
	require.NoError(t, err)
	defer owner.Close(ctx)
	require.NoError(t, owner.QueryRow(ctx, `SELECT sale_stopped FROM commerce.sale_event WHERE id = $1`, ev).Scan(&stopped))
	require.True(t, stopped)
}
