//go:build int

package main

import (
	"context"
	"encoding/json"
	"io"
	"log/slog"
	"net"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/stretchr/testify/require"
	healthpb "google.golang.org/grpc/health/grpc_health_v1"

	"github.com/dticket/backend/internal/api"
	"github.com/dticket/backend/internal/commerce/app"
	"github.com/dticket/backend/internal/platform/grpcx"
	"github.com/dticket/backend/internal/testkit"
)

func freeAddr(t *testing.T) string {
	t.Helper()
	l, err := net.Listen("tcp", "127.0.0.1:0")
	require.NoError(t, err)
	a := l.Addr().String()
	require.NoError(t, l.Close())
	return a
}

// TestRunServesHealthAndGRPC: cmd/catalog on its own role and schema (svc_catalog, search_path catalog) beside
// a real cmd/commerce (svc_commerce): /healthz, the internal /readyz, its gRPC health SERVING; the public
// catalog and the backoffice answer from catalog's tables, and a sale command (an event cancel) goes to
// commerce's SaleStateService over gRPC as caller catalog before catalog records it in its own rows, its
// outbox (catalog.outbox) and its audit log.
func TestRunServesHealthAndGRPC(t *testing.T) {
	ctx := context.Background()
	base := testkit.StartPG(t)
	rurl := testkit.StartRedis(t)
	log := slog.New(slog.NewTextHandler(io.Discard, nil))

	// commerce
	commerceGRPC := freeAddr(t)
	ccfg, err := app.LoadConfig(map[string]string{"COMMERCE_DATABASE_URL": testkit.ServiceURL(t, base, "commerce"), "REDIS_URL": rurl,
		"APP_ENV": "test", "API_GRPC_ADDR": commerceGRPC, "API_INTERNAL_ADDR": freeAddr(t), "KAFKA_BROKERS": "127.0.0.1:1"})
	require.NoError(t, err)
	cln, err := net.Listen("tcp", "127.0.0.1:0")
	require.NoError(t, err)
	cctx, ccancel := context.WithCancel(ctx)
	cdone := make(chan error, 1)
	go func() { cdone <- app.Run(cctx, ccfg, log, cln) }()
	t.Cleanup(func() { ccancel(); require.NoError(t, <-cdone) })

	// catalog
	grpcAddr, internalAddr := freeAddr(t), freeAddr(t)
	cfg, err := api.LoadCatalogConfig(map[string]string{"CATALOG_DATABASE_URL": testkit.ServiceURL(t, base, "catalog"),
		"APP_ENV": "test", "STAFF_AUTH_MODE": "mock", "CATALOG_GRPC_ADDR": grpcAddr, "CATALOG_INTERNAL_ADDR": internalAddr,
		"COMMERCE_GRPC_ADDR": commerceGRPC, "KAFKA_BROKERS": "127.0.0.1:1"})
	require.NoError(t, err)
	_, err = api.LoadCatalogConfig(map[string]string{"CATALOG_DATABASE_URL": base, "APP_ENV": "test"})
	require.ErrorContains(t, err, `want "catalog"`)
	_, err = api.LoadCatalogConfig(map[string]string{"APP_ENV": "test", "CATALOG_DATABASE_URL": "postgres://u:p@h:5432/catalog", "INVENTORY_ADMIN": "inprocess"})
	require.ErrorContains(t, err, "INVENTORY_ADMIN=inprocess")
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	require.NoError(t, err)
	rctx, cancel := context.WithCancel(ctx)
	done := make(chan error, 1)
	go func() { done <- run(rctx, cfg, log, ln) }()
	t.Cleanup(func() { cancel(); require.NoError(t, <-done) })
	baseURL := "http://" + ln.Addr().String()

	get := func(url string) int {
		res, err := http.Get(url)
		if err != nil {
			return 0
		}
		_ = res.Body.Close()
		return res.StatusCode
	}
	require.Eventually(t, func() bool { return get(baseURL+"/healthz") == 200 }, 10*time.Second, 50*time.Millisecond)
	require.Eventually(t, func() bool { return get("http://"+internalAddr+"/readyz") == 200 }, 10*time.Second, 50*time.Millisecond)
	cc, err := grpcx.Dial(ctx, grpcAddr, grpcx.ClientOptions{Caller: "commerce"})
	require.NoError(t, err)
	defer cc.Close()
	hctx, hcancel := context.WithTimeout(ctx, 2*time.Second)
	defer hcancel()
	h, err := healthpb.NewHealthClient(cc).Check(hctx, &healthpb.HealthCheckRequest{})
	require.NoError(t, err)
	require.Equal(t, healthpb.HealthCheckResponse_SERVING, h.GetStatus())
	require.Equal(t, 200, get(baseURL+"/v1/events"), "the public catalog on catalog's tables")

	owner, err := pgx.Connect(ctx, base)
	require.NoError(t, err)
	defer owner.Close(ctx)
	cat := uuid.NewString()
	_, err = owner.Exec(ctx, `INSERT INTO catalog.category (id, name) VALUES ($1, 'Âm nhạc')`, cat)
	require.NoError(t, err)
	call := func(method, path, body string) (int, map[string]any) {
		req, _ := http.NewRequest(method, baseURL+path, strings.NewReader(body))
		req.Header.Set("Content-Type", "application/json")
		req.Header.Set("X-Dev-Staff", "00000000-0000-4000-8000-0000000000a1")
		res, err := http.DefaultClient.Do(req)
		require.NoError(t, err)
		defer res.Body.Close()
		var out map[string]any
		_ = json.NewDecoder(res.Body).Decode(&out)
		return res.StatusCode, out
	}
	code, ev := call("POST", "/v1/admin/events", `{"slug":"tach-catalog","title":"Tách catalog","categoryId":"`+cat+`","organizerName":"BTC"}`)
	require.Equal(t, 201, code, ev)
	id := ev["id"].(string)
	code, out := call("POST", "/v1/admin/events/"+id+"/cancel", `{"reason":"thử"}`)
	require.Equal(t, 200, code, out)
	require.Equal(t, "CANCELLED", out["status"])
	var cancelled bool
	require.NoError(t, owner.QueryRow(ctx, `SELECT cancelled FROM commerce.sale_event WHERE id = $1`, id).Scan(&cancelled))
	require.True(t, cancelled, "commerce applied the command (gRPC, caller catalog)")
	var facts, audits int
	require.NoError(t, owner.QueryRow(ctx, `SELECT (SELECT count(*) FROM catalog.outbox WHERE key = $1 AND type = 'catalog.event.cancelled'),
	    (SELECT count(*) FROM catalog.audit_log WHERE target = $1 AND action = 'CATALOG_EVENT_CANCEL')`, id).Scan(&facts, &audits))
	require.Equal(t, []int{1, 1}, []int{facts, audits}, "catalog's own outbox and audit log")
}
