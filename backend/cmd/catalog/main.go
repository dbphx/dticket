// Command catalog is the catalog service (plan services-split Task 12): the public catalog (GET /v1/events,
// /v1/events/{slug}), the backoffice catalog API (/v1/admin/* except the e-mail and risk-flag routes: events,
// shows, ticket type definitions, venues and seat maps, cover images), the cover image jobs (media.process,
// media.abandoned), the relay of catalog.outbox (catalog.event.state snapshots and catalog facts) and the
// availability projection (group catalog.availability ← dticket.commerce.availability.v1).
//
// Commerce is reached over gRPC as caller catalog (COMMERCE_GRPC_ADDR): SaleStateService (stop, resume, cancel:
// commerce first, then catalog's own transaction; 503 when commerce is unreachable), SaleControlService (the
// committed snapshot pushed after each admin write), InventoryAdminService and ReportService (capacity, seats,
// the admin pages' stock).
//
// Listeners: CATALOG_HTTP_ADDR (default :4022: the routes and /healthz; the gateway routes /v1/events* and
// :8081 /v1/admin/* here), CATALOG_GRPC_ADDR (default :9022, never published: grpc.health.v1; no client of
// CatalogQueryService exists yet, so it is not served), CATALOG_INTERNAL_ADDR (default :9122: /healthz,
// /readyz, /metrics). Configuration: api.LoadCatalogConfig; with -envfile (dev only) the repo's .env.example,
// .env and .env.local are loaded first (process env wins).
package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"log/slog"
	"net"
	"net/http"
	"os"
	"os/signal"
	"path/filepath"
	"strings"
	"syscall"
	"time"

	"google.golang.org/grpc"

	commercev1 "github.com/dticket/backend/gen/dticket/commerce/v1"
	"github.com/dticket/backend/internal/api"
	"github.com/dticket/backend/internal/catalog"
	"github.com/dticket/backend/internal/catalogadmin"
	"github.com/dticket/backend/internal/jobs"
	"github.com/dticket/backend/internal/media"
	"github.com/dticket/backend/internal/platform"
	"github.com/dticket/backend/internal/platform/grpcx"
	platformhealth "github.com/dticket/backend/internal/platform/health"
	"github.com/dticket/backend/internal/platform/kafkax"
	"github.com/dticket/backend/internal/platform/outboxrelay"
	"github.com/dticket/backend/internal/platform/tracing"
	"github.com/dticket/backend/internal/wr/adapters"
)

func main() {
	envfile := flag.Bool("envfile", false, "dev: load <root>/.env.example, .env, .env.local (process env wins)")
	root := flag.String("root", "", "repo root for -envfile (default: nearest ancestor of the cwd with .env.example)")
	healthcheck := flag.Bool("healthcheck", false, "GET this host's CATALOG_INTERNAL_ADDR /healthz; exit 0 on 2xx (container HEALTHCHECK)")
	flag.Parse()
	if *envfile {
		if err := loadEnvFiles(*root); err != nil {
			fmt.Fprintln(os.Stderr, "[catalog] env files:", err)
			os.Exit(1)
		}
	}
	env := environ()
	if *healthcheck {
		port := "9122"
		if a := env["CATALOG_INTERNAL_ADDR"]; a != "" {
			if _, p, err := net.SplitHostPort(a); err == nil && p != "" {
				port = p
			}
		}
		if err := platform.Healthcheck("http://127.0.0.1:"+port+"/healthz", 2*time.Second); err != nil {
			fmt.Fprintln(os.Stderr, "[catalog] unhealthy:", err)
			os.Exit(1)
		}
		os.Exit(0)
	}
	log := platform.NewLogger(env["LOG_LEVEL"])
	slog.SetDefault(log)
	cfg, err := api.LoadCatalogConfig(env)
	if err != nil {
		log.Error("invalid configuration", "err", err.Error())
		os.Exit(1)
	}
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	if err := run(ctx, cfg, log, nil); err != nil {
		log.Error("catalog failed", "err", err.Error())
		os.Exit(1)
	}
}

// run serves until ctx is done, then drains. ln overrides the HTTP listener (tests).
func run(ctx context.Context, cfg api.CatalogConfig, log *slog.Logger, ln net.Listener) error {
	shutdownTracing, err := tracing.Init(ctx, "catalog")
	if err != nil {
		return fmt.Errorf("tracing: %w", err)
	}
	defer func() {
		tctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 5*time.Second)
		defer cancel()
		_ = shutdownTracing(tctx)
	}()
	pool, err := platform.NewNamedServicePGPool(ctx, cfg.DatabaseURL, int32(cfg.PGMaxConns), 0, api.CatalogSchema, cfg.DevEnv, "request")
	if err != nil {
		return fmt.Errorf("postgres: %w", err)
	}
	defer pool.Close()
	// background work (jobs, relay, projection) never takes a request's connection
	wpool, err := platform.NewNamedServicePGPool(ctx, cfg.DatabaseURL, int32(cfg.WorkerPGMaxConns), 0, api.CatalogSchema, cfg.DevEnv, "worker")
	if err != nil {
		return fmt.Errorf("postgres (workers): %w", err)
	}
	defer wpool.Close()
	// the sale commands' per-event advisory locks (catalogadmin saleLock): one connection per command in flight,
	// held across commerce's call and catalog's transaction, never a request's connection. Session advisory
	// locks need a session-stable connection, so its URL (CATALOG_SALE_LOCK_DATABASE_URL) may bypass a pooler.
	if cfg.SaleLockViaPooler() {
		log.Warn("CATALOG_SALE_LOCK_DATABASE_URL is not set: the sale-lock pool uses CATALOG_DATABASE_URL; behind a " +
			"transaction pooler its session advisory locks do not hold (set it to postgres directly, :5432)")
	}
	lpool, err := platform.NewNamedServicePGPool(ctx, cfg.SaleLockDatabaseURL, int32(cfg.SaleLockPGMaxConns), 0, api.CatalogSchema, cfg.DevEnv, "sale_lock")
	if err != nil {
		return fmt.Errorf("postgres (sale locks, CATALOG_SALE_LOCK_DATABASE_URL): %w", err)
	}
	defer lpool.Close()

	// commerce's gRPC, as caller catalog (mTLS outside dev: catalog's certificate, server name commerce)
	cc, err := dialCommerce(cfg)
	if err != nil {
		return err
	}
	defer func() { _ = cc.Close() }()

	producer, err := kafkax.NewProducer(kafkax.ProducerConfig{Brokers: cfg.KafkaBrokers, Security: cfg.KafkaSecurity, ClientID: "catalog-outbox-relay", Log: log})
	if err != nil {
		return fmt.Errorf("kafka producer: %w", err)
	}
	defer producer.Close()
	// catalog.outbox → Kafka: the relay is the only producer, never on a request path (Kafka down: the rows wait)
	relay := outboxrelay.New(outboxrelay.Options{Pool: wpool, Producer: producer, Routes: outboxrelay.CatalogRoutes,
		Schema: api.CatalogSchema, Log: log})
	rctx, stopRelay := context.WithCancel(context.WithoutCancel(ctx))
	relayDone := make(chan struct{})
	go func() { _ = relay.Run(rctx); close(relayDone) }()
	defer func() { stopRelay(); <-relayDone }()

	runner := jobs.NewRunner(wpool, log)
	runner.Every("outbox.cleanup", time.Hour, func(ctx context.Context) error {
		_, err := outboxrelay.Cleanup(ctx, wpool)
		return err
	})
	// cover images (01 §1.6): media.process re-encodes uploads, media.abandoned sweeps; without S3 settings the
	// upload routes answer 503 MEDIA_UNAVAILABLE
	var store media.Store
	if cfg.MediaEnabled {
		s3, err := media.NewS3Store(media.StoreConfig{Endpoint: cfg.S3Endpoint, PublicEndpoint: cfg.S3PublicEndpoint,
			Region: cfg.S3Region, AccessKey: cfg.S3AccessKey, SecretKey: cfg.S3SecretKey, UseSSL: cfg.S3UseSSL, Bucket: cfg.S3Bucket,
			UploadBucket: cfg.S3UploadBucket})
		if err != nil {
			log.Error("media disabled", "reason", err.Error())
		} else {
			store = s3
		}
	} else {
		log.Warn("media disabled: cover uploads answer 503 MEDIA_UNAVAILABLE", "reason", cfg.MediaDisabledReason)
	}
	if store != nil {
		media.NewService(wpool, store, cfg.MediaPublicBaseURL, log).Register(runner)
	}

	// commerce.availability → availability_proj (group catalog.availability, DLQ), in either AVAILABILITY_SOURCE
	// mode, so that the projection is current whichever the public catalog reads
	aproj, err := kafkax.NewConsumer((&catalog.AvailabilityProjection{Pool: wpool, Log: log}).Config(cfg.KafkaBrokers).WithSecurity(cfg.KafkaSecurity))
	if err != nil {
		return fmt.Errorf("availability projection consumer: %w", err)
	}
	actx, stopProj := context.WithCancel(context.WithoutCancel(ctx))
	projDone := make(chan struct{})
	go func() { _ = aproj.Run(actx); close(projDone) }()
	defer func() { stopProj(); <-projDone }()

	staff := staffAuth(cfg.StaffAuthMode)
	admin := catalogadmin.New(catalogadmin.NewRepo(pool).WithMediaBase(cfg.MediaPublicBaseURL).WithSaleLockPool(lpool), staff, log).
		WithSaleState(commercev1.NewSaleStateServiceClient(cc)).WithSaleControl(commercev1.NewSaleControlServiceClient(cc)).
		WithInventory(catalogadmin.GRPCInventory(cc))
	if store != nil {
		admin.WithMedia(media.NewService(pool, store, cfg.MediaPublicBaseURL, log))
	}
	// catalog.projection.drift (60 s, leased): events commerce has not applied are re-pushed; what stays behind
	// is dticket_projection_drift and an alert=P1 log
	admin.RegisterDrift(runner)
	wctx, stopWorkers := context.WithCancel(context.WithoutCancel(ctx))
	workersDone := make(chan struct{})
	go func() { _ = runner.Run(wctx); close(workersDone) }()
	defer func() { stopWorkers(); <-workersDone }()
	h := api.NewServer(api.Deps{Pool: pool, Log: log, Service: "catalog", Admin: admin,
		Catalog: catalog.New(catalog.NewRepo(pool).WithMediaBase(cfg.MediaPublicBaseURL), log)})

	// readiness: PG fatal; Kafka reported, never fatal (the relay keeps the rows)
	ready := platformhealth.New(platformhealth.Ping("postgres", pool.Ping), platformhealth.Optional("kafka", producer.Ping)).WithLog(log)
	iln, err := net.Listen("tcp", cfg.InternalAddr)
	if err != nil {
		return fmt.Errorf("listen %s: %w", cfg.InternalAddr, err)
	}
	ihs := &http.Server{Handler: platformhealth.InternalHandler(ready), ReadHeaderTimeout: 10 * time.Second}
	go func() { _ = ihs.Serve(iln) }()
	defer func() { _ = ihs.Close() }()

	so := grpcx.ServerOptions{Name: "catalog", Log: log, Authz: grpcx.Allowlist, Dev: cfg.DevEnv}
	if cfg.GRPCTLS.Set() || !cfg.DevEnv {
		tc, err := grpcx.ServerTLS(cfg.GRPCTLS)
		if err != nil {
			return fmt.Errorf("grpc server: %w", err)
		}
		so.TLS = tc
	}
	gs := grpcx.NewServer(so)
	ready.GRPC(gs)
	gln, err := net.Listen("tcp", cfg.GRPCAddr)
	if err != nil {
		return fmt.Errorf("listen %s: %w", cfg.GRPCAddr, err)
	}
	go func() { _ = gs.Serve(gln) }()
	defer stopGRPC(gs, 5*time.Second)

	if ln == nil {
		if ln, err = net.Listen("tcp", cfg.HTTPAddr); err != nil {
			return fmt.Errorf("listen %s: %w", cfg.HTTPAddr, err)
		}
	}
	hs := &http.Server{Handler: h, ReadHeaderTimeout: 30 * time.Second, IdleTimeout: 72 * time.Second}
	serveErr := make(chan error, 1)
	go func() { serveErr <- hs.Serve(ln) }()
	log.Info("catalog listening", "addr", ln.Addr().String(), "grpc", gln.Addr().String(), "internal", iln.Addr().String(),
		"commerce_grpc", cfg.CommerceGRPCAddr)

	select {
	case <-ctx.Done():
	case err := <-serveErr:
		return fmt.Errorf("http server: %w", err)
	}
	log.Info("catalog shutting down")
	sctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 15*time.Second)
	defer cancel()
	return hs.Shutdown(sctx)
}

// dialCommerce is catalog's one connection to commerce's gRPC: the sale and inventory writes are never retried,
// the inventory / report reads are (UNAVAILABLE).
func dialCommerce(cfg api.CatalogConfig) (*grpc.ClientConn, error) {
	o := grpcx.ClientOptions{Caller: "catalog",
		RetryReads: commerceRetryReads()}
	if cfg.GRPCTLS.Set() {
		tc, err := grpcx.ClientTLS(cfg.GRPCTLS, cfg.CommerceGRPCServerName)
		if err != nil {
			return nil, err
		}
		o.TLS = tc
	}
	cc, err := grpcx.Dial(context.Background(), cfg.CommerceGRPCAddr, o)
	if err != nil {
		return nil, fmt.Errorf("commerce grpc: %w", err)
	}
	return cc, nil
}

// stopGRPC drains in-flight calls (GracefulStop) for at most d, then closes what is left (Stop).
func stopGRPC(s *grpc.Server, d time.Duration) {
	done := make(chan struct{})
	go func() { s.GracefulStop(); close(done) }()
	select {
	case <-done:
	case <-time.After(d):
		s.Stop()
		<-done
	}
}

// staffAuth picks the admin staff authenticator (STAFF_AUTH_MODE, validated by LoadCatalogConfig).
func staffAuth(mode string) adapters.StaffAuth {
	if mode == "mock" {
		return adapters.MockStaffAuth{}
	}
	return adapters.RealStaffAuth{}
}

func environ() map[string]string {
	m := map[string]string{}
	for _, kv := range os.Environ() {
		if k, v, ok := strings.Cut(kv, "="); ok {
			m[k] = v
		}
	}
	return m
}

func loadEnvFiles(root string) error {
	if root == "" {
		dir, err := os.Getwd()
		if err != nil {
			return err
		}
		for {
			if _, err := os.Stat(filepath.Join(dir, ".env.example")); err == nil {
				root = dir
				break
			}
			parent := filepath.Dir(dir)
			if parent == dir {
				return errors.New("no .env.example in the working directory or its ancestors; pass -root")
			}
			dir = parent
		}
	}
	return platform.LoadEnvFiles(filepath.Join(root, ".env.local"), filepath.Join(root, ".env"), filepath.Join(root, ".env.example"))
}

// commerceRetryReads are the commerce reads the client retries on UNAVAILABLE (grpcx.ReadMethods: Get*, List*,
// …): the inventory and report reads, and SaleControlService.GetAppliedVersions (the drift check). Writes
// (ApplyEventState, the inventory admin commands) never.
func commerceRetryReads() []string {
	return grpcx.ReadMethods(commercev1.InventoryAdminService_ServiceDesc, commercev1.ReportService_ServiceDesc,
		commercev1.SaleControlService_ServiceDesc)
}
