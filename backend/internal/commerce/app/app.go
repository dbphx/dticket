// Package app is the commerce service (plan services-split Task 12; the former monolith cmd/api): orders,
// payments, holds and the inventory, the admission guard, risk, its gRPC (SaleStateService,
// SaleControlService, InventoryAdminService, ReportService, OrderQueryService), the relay of commerce.outbox,
// the availability publisher and the projections it consumes (catalog event state, identity customer state).
// cmd/commerce runs it; cmd/api is its deprecated alias for one release.
//
// Configuration is the process environment (internal/api LoadConfig). With -envfile (dev only), the repo's
// .env.example, .env and .env.local are loaded first, precedence: process env > .env.local > .env >
// .env.example (same as cmd/queue). The database is COMMERCE_DATABASE_URL (required; DATABASE_URL is never
// read, GO-API-147): role svc_commerce in deployments, e.g.
// postgres://svc_commerce:…@pgbouncer:6432/commerce?search_path=commerce. Without a search_path it is set to
// commerce; any other is refused. Commerce reads identity, catalog and the waiting room only through its
// projections and their gRPC: the rollbacks that ran another service here or read its schema were removed
// with database-per-service (api.LoadConfig refuses them).
//
// -check-projection (an audit): compares commerce's sale projection (COMMERCE_OWNER_DATABASE_URL) with
// catalog's tables (CATALOG_OWNER_DATABASE_URL), saleproj.Drift, prints the counts per kind and exits 1 when
// any is non-zero.
package app

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"log/slog"
	"net"
	"net/http"
	"os"
	"os/signal"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/redis/go-redis/v9"
	"google.golang.org/grpc"

	identityv1 "github.com/dticket/backend/gen/dticket/identity/v1"

	"github.com/dticket/backend/internal/api"
	"github.com/dticket/backend/internal/blocklist"
	"github.com/dticket/backend/internal/commerce"
	"github.com/dticket/backend/internal/commerce/commercehttp"
	"github.com/dticket/backend/internal/commerce/instances"
	"github.com/dticket/backend/internal/guard"
	"github.com/dticket/backend/internal/idempotency"
	invadmin "github.com/dticket/backend/internal/inventory/admin"
	"github.com/dticket/backend/internal/inventory/availability"
	"github.com/dticket/backend/internal/jobs"
	notifadmin "github.com/dticket/backend/internal/notification/admin"
	"github.com/dticket/backend/internal/orders"
	"github.com/dticket/backend/internal/orders/saleproj"
	"github.com/dticket/backend/internal/payments"
	"github.com/dticket/backend/internal/platform"
	"github.com/dticket/backend/internal/platform/auditlog"
	"github.com/dticket/backend/internal/platform/grpcx"
	platformhealth "github.com/dticket/backend/internal/platform/health"
	"github.com/dticket/backend/internal/platform/kafkax"
	"github.com/dticket/backend/internal/platform/outboxrelay"
	"github.com/dticket/backend/internal/platform/proxyaddr"
	"github.com/dticket/backend/internal/platform/reqinfo"
	"github.com/dticket/backend/internal/platform/tracing"
	"github.com/dticket/backend/internal/ratelimit"
	"github.com/dticket/backend/internal/risk"
	"github.com/dticket/backend/internal/wr/adapters"
	"github.com/dticket/backend/internal/wr/apihealth"
)

// ShutdownTimeout bounds the http drain.
const ShutdownTimeout = 15 * time.Second

// Schema is commerce's schema (its DSN's search_path).
const Schema = "commerce"

// Main is the process entry of cmd/commerce and of its alias cmd/api (name: the log prefix and the command
// name in messages). deprecated logs a WARN at startup (the cmd/api alias).
func Main(name, deprecated string) {
	envfile := flag.Bool("envfile", false, "dev: load <root>/.env.example, .env, .env.local (process env wins)")
	root := flag.String("root", "", "repo root for -envfile (default: nearest ancestor of the cwd with .env.example)")
	healthcheck := flag.Bool("healthcheck", false, "GET this host's API_PORT /healthz; exit 0 on 2xx (container HEALTHCHECK)")
	checkProjection := flag.Bool("check-projection", false, "audit: compare commerce's sale projection with catalog's tables (CATALOG_ / COMMERCE_OWNER_DATABASE_URL), exit 1 on drift")
	flag.Parse()

	if *envfile {
		if err := loadEnvFiles(*root); err != nil {
			fmt.Fprintf(os.Stderr, "[%s] env files: %v\n", name, err)
			os.Exit(1)
		}
	}
	env := environ()
	if *healthcheck {
		if err := platform.Healthcheck(platform.LocalHealthURL(env, 4023, "/healthz", "API_PORT", "API_STUB_PORT"), 2*time.Second); err != nil {
			fmt.Fprintf(os.Stderr, "[%s] unhealthy: %v\n", name, err)
			os.Exit(1)
		}
		os.Exit(0)
	}
	log := platform.NewLogger(env["LOG_LEVEL"])
	slog.SetDefault(log)
	if deprecated != "" {
		log.Warn(deprecated)
	}
	ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGTERM, syscall.SIGINT)
	defer stop()
	if *checkProjection {
		os.Exit(runCheckProjection(ctx, env, log))
	}
	cfg, err := LoadConfig(env)
	if err != nil {
		log.Error("invalid configuration", "err", err.Error())
		os.Exit(1)
	}
	if err := Run(ctx, cfg, log, nil); err != nil {
		log.Error(name+" failed", "err", err.Error())
		os.Exit(1)
	}
}

// LoadConfig is api.LoadConfig with DatabaseURL = COMMERCE_DATABASE_URL (required), search_path commerce.
func LoadConfig(env map[string]string) (api.Config, error) {
	cfg, err := api.LoadConfig(env)
	if err != nil {
		return cfg, err
	}
	if cfg.DatabaseURL = strings.TrimSpace(env["COMMERCE_DATABASE_URL"]); cfg.DatabaseURL == "" {
		return cfg, errors.New("COMMERCE_DATABASE_URL is required")
	}
	switch sp := platform.SearchPathOf(cfg.DatabaseURL); sp {
	case "":
		if cfg.DatabaseURL, err = platform.WithSearchPath(cfg.DatabaseURL, Schema); err != nil {
			return cfg, fmt.Errorf("COMMERCE_DATABASE_URL: %w", err)
		}
	case Schema:
	default:
		return cfg, fmt.Errorf("COMMERCE_DATABASE_URL: search_path %q, want %q", sp, Schema)
	}
	return cfg, nil
}

// runCheckProjection is -check-projection: saleproj.Drift on catalog's database (CATALOG_OWNER_DATABASE_URL,
// search_path catalog) and commerce's (COMMERCE_OWNER_DATABASE_URL, search_path commerce), the owner DSNs of
// cmd/migrate; exit 2 when either is missing or unreachable.
func runCheckProjection(ctx context.Context, env map[string]string, log *slog.Logger) int {
	open := func(key, schema string) (*pgxpool.Pool, error) {
		u := strings.TrimSpace(env[key])
		if u == "" {
			return nil, fmt.Errorf("%s is required", key)
		}
		u, err := platform.WithSearchPath(u, schema)
		if err != nil {
			return nil, fmt.Errorf("%s: %w", key, err)
		}
		return platform.NewNamedServicePGPool(ctx, u, 2, 0, schema, platform.IsDevelopment(env), "check_projection")
	}
	cpool, err := open("CATALOG_OWNER_DATABASE_URL", api.CatalogSchema)
	if err != nil {
		log.Error("check-projection: postgres (catalog)", "err", err.Error())
		return 2
	}
	defer cpool.Close()
	pool, err := open("COMMERCE_OWNER_DATABASE_URL", Schema)
	if err != nil {
		log.Error("check-projection: postgres (commerce)", "err", err.Error())
		return 2
	}
	defer pool.Close()
	d, err := saleproj.Drift(ctx, cpool, pool)
	if err != nil {
		log.Error("check-projection", "err", err.Error())
		return 2
	}
	b, _ := json.Marshal(d)
	fmt.Println(string(b))
	for _, n := range d {
		if n > 0 {
			return 1
		}
	}
	return 0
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
	// LoadEnvFiles never overrides: highest precedence first.
	return platform.LoadEnvFiles(filepath.Join(root, ".env.local"), filepath.Join(root, ".env"), filepath.Join(root, ".env.example"))
}

// Run connects PG and Redis, serves until ctx is done, then drains. ln overrides the listen address (tests:
// the gRPC and internal listeners then take free loopback ports).
func Run(ctx context.Context, cfg api.Config, log *slog.Logger, ln net.Listener) error {
	// OTLP export only when OTEL_EXPORTER_OTLP_ENDPOINT is set; else traceparent propagation only
	shutdownTracing, err := tracing.Init(ctx, "commerce")
	if err != nil {
		return fmt.Errorf("tracing: %w", err)
	}
	defer func() {
		tctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 5*time.Second)
		defer cancel()
		_ = shutdownTracing(tctx)
	}()
	log.Info("tracing", "otlp", tracing.Enabled())
	pool, err := platform.NewNamedServicePGPool(ctx, cfg.DatabaseURL, int32(cfg.PGMaxConns), 0, Schema, cfg.DevEnv, "request")
	if err != nil {
		return fmt.Errorf("postgres: %w", err)
	}
	defer pool.Close()
	// background workers get their own pool: they never take a request's connection (07 §2)
	wpool, err := platform.NewNamedServicePGPool(ctx, cfg.DatabaseURL, int32(cfg.WorkerPGMaxConns), 0, Schema, cfg.DevEnv, "worker")
	if err != nil {
		return fmt.Errorf("postgres (workers): %w", err)
	}
	defer wpool.Close()
	rdb, err := platform.NewRedis(cfg.RedisURL, platform.RedisTuning{CAFile: cfg.RedisCAFile})
	if err != nil {
		return fmt.Errorf("redis: %w", err)
	}
	defer rdb.Close()

	// the guard gets its own Redis client, tuned for its down / slow split (B1, guard.TuneRedisOptions)
	grdb, err := newGuardRedis(cfg.RedisURL, cfg.RedisCAFile)
	if err != nil {
		return fmt.Errorf("guard redis: %w", err)
	}
	defer grdb.Close()
	// holds, orders, payments and the guard's show → event lookup read commerce's sale projection (sale_event /
	// sale_show, plan services-split Task 10); the guard's PG reads of the waiting room (Resolve, the Redis-down
	// fallbacks) commerce.wr_queue / wr_revocation (Task 14).
	// live replica count (Postgres heartbeat): the Redis-down hold limiter shares holdRate over it; API_TASK_COUNT
	// is only the fallback while no good count is known
	hostname, _ := os.Hostname()
	var rnd [4]byte
	_, _ = rand.Read(rnd[:])
	replicas := instances.New(wpool, hostname+"-"+hex.EncodeToString(rnd[:]), instances.Options{Fallback: cfg.ApiTaskCount, Log: log})
	rctx0, stopReplicas := context.WithCancel(context.WithoutCancel(ctx))
	replicasDone := make(chan struct{})
	go func() { replicas.Run(rctx0); close(replicasDone) }()
	defer func() { stopReplicas(); <-replicasDone }()
	g := guard.New(guard.Deps{Redis: grdb, Pool: pool, JwksURL: cfg.WrJwksURL, TaskCount: replicas.Count, Log: log})
	tp, err := proxyaddr.New(&cfg.TrustProxyHops, cfg.TrustProxyCIDRs)
	if err != nil {
		return err
	}
	// the audit log (platform/auditlog; GO-API-131 phase 2): http, gateway and limit records, fire-and-forget on
	// a Kafka client of its own (never the outbox relay's). Kafka down: records are dropped and counted, selling
	// is not touched. Stopped last (deferred first): the workers' gateway records are flushed too, for ≤ 2 s.
	acfg := cfg.Audit
	acfg.Service, acfg.Log = Schema, log
	stopAudit, err := auditlog.Start(acfg)
	if err != nil {
		return fmt.Errorf("audit log: %w", err)
	}
	defer stopAudit()
	// the identity Redis client (rate limits, risk, the blocklist marker): short timeouts, no command retry
	// (I4, M1)
	irdb, err := newIdentityRedis(cfg.RedisURL, cfg.RedisCAFile)
	if err != nil {
		return fmt.Errorf("identity redis: %w", err)
	}
	defer irdb.Close()
	// identity (plan services-split Task 8): cmd/identity owns /v1/auth/*, /v1/me and /dev/*; buyer tokens are
	// verified against its JWKS (cached: max-age 5 min, an unknown kid refetches at most once per 30 s,
	// stale-if-error 1 h; no per-request call to identity) and the blocklist's locked set comes from
	// commerce.customer_proj.
	auth := api.NewRemoteBuyerAuth(cfg.IdentityJwksURL, cfg.IdentityIssuer, cfg.IdentityAudience, log)
	blocked := blocklist.New(blocklist.Options{Redis: irdb, Source: blocklist.ProjectionSource{Pool: pool}, Log: log})
	// an admin block holds at once (Redis marker, identity client: short timeouts, no retry) and survives a
	// Redis data loss (the locked set, refreshed every 2 s; round 5 I5)
	bctx, stopBlocked := context.WithCancel(context.WithoutCancel(ctx))
	defer stopBlocked()
	go blocked.Run(bctx)
	auth.SetBlocked(blocked.Blocked)
	log.Info("identity", "jwks", cfg.IdentityJwksURL, "grpc", cfg.IdentityGRPCAddr)

	grpcAddr := testAddr(cfg.GRPCAddr, ln)
	gln, err := net.Listen("tcp", grpcAddr)
	if err != nil {
		return fmt.Errorf("grpc listener: %w", err)
	}
	defer func() { _ = gln.Close() }()
	icc, err := dialIdentity(cfg)
	if err != nil {
		return err
	}
	defer func() { _ = icc.Close() }()

	// B2 (chaos CH-09): the order route's health feeds the auto-brake (spec 06 §6.4) through Redis
	health := apihealth.NewRecorder(nil)
	host, _ := os.Hostname()
	pctx, stopPublish := context.WithCancel(context.WithoutCancel(ctx))
	defer stopPublish()
	go apihealth.NewPublisher(apihealth.PublisherOptions{Redis: rdb, Recorder: health, PodID: apihealth.PodID(host, os.Getpid()), Log: log}).Run(pctx)

	// job queue + periodic tasks (07 §4.4, §6): hold.expire, the inventory sweeper, idempotency key expiry
	// payments (07 §3.2–§3.4): one set of gateways for both pools (the mock keeps its results in memory)
	providers := paymentProviders(cfg)
	runner := jobs.NewRunner(wpool, log)
	payWorker := payments.NewService(wpool, log, providers...)
	payWorker.UnconfirmedAfter = cfg.PaymentUnconfirmedAfter // PAYMENT_UNCONFIRMED incidents (GO-API-127)
	// checkout anti-bot (07 §8.1): flags and score (risk). The score read and the backoffice use the request
	// pool; evaluations (async after commit, drained at shutdown) get their own small pool, capped in flight
	// at its size, so they never compete with hold expiry / payment queries on the worker pool
	rpool, err := platform.NewNamedServicePGPool(ctx, cfg.DatabaseURL, int32(cfg.RiskPGMaxConns), 0, Schema, cfg.DevEnv, "risk")
	if err != nil {
		return fmt.Errorf("postgres (risk): %w", err)
	}
	defer rpool.Close()
	riskSvc := risk.NewService(risk.Options{Pool: pool, EvalPool: rpool, Redis: irdb, Log: log, BlockScore: cfg.RiskBlockScore,
		MaxInFlight: cfg.RiskPGMaxConns, Customers: risk.GRPCBlocker{Client: identityv1.NewCustomerAdminServiceClient(icc)}})
	defer riskSvc.Wait()
	payWorker.Risk = riskSvc // PAYMENT_FANOUT when the query worker makes an order PAID
	// payment.query, refund.execute, payments.reconcile (daily after 03:00 ICT), inventory.invariants (hourly)
	payWorker.Register(runner)
	orderWorker := orders.NewService(wpool, log)
	orderWorker.Payments = payWorker // hold expiry step (1): query PENDING attempts first
	// hold.expire, inventory.sweeper, orders.cancel_show (closing the orders of a show / event cancel, queued by
	// commerce's SaleStateService)
	orderWorker.Register(runner)
	// ticketing is cmd/ticketing's (order.paid on Kafka, plan services-split Task 5)
	idemStore := idempotency.NewStore(wpool)
	runner.Every("idempotency.cleanup", time.Hour, func(ctx context.Context) error {
		_, err := idemStore.DeleteExpired(ctx)
		return err
	})
	runner.Every("instances.cleanup", time.Hour, replicas.Cleanup)
	// the revocations of sessions that ended more than 8 days ago (the guard's projection, Task 14)
	runner.Every("guard.revocation.cleanup", time.Hour, func(ctx context.Context) error {
		_, err := guard.CleanupRevocations(ctx, wpool)
		return err
	})
	// risk_checkout_event only feeds the fan-out windows (≤ 24 h)
	runner.Every("risk.cleanup", time.Hour, func(ctx context.Context) error {
		_, err := riskSvc.CleanupCheckoutEvents(ctx)
		return err
	})
	// commerce.outbox → Kafka (plan services-split, "Outbox and relay"): the relay is the only producer and runs
	// beside the request path, never on it (dt-seq-src "commerce"). Kafka down: commerce serves as before, rows
	// stay pending (dticket_outbox_pending) and drain once it is back. The producer does not connect until it
	// publishes.
	producer, err := kafkax.NewProducer(kafkax.ProducerConfig{Brokers: cfg.KafkaBrokers, Security: cfg.KafkaSecurity, ClientID: "commerce-outbox-relay", Log: log})
	if err != nil {
		return fmt.Errorf("kafka producer: %w", err)
	}
	defer producer.Close()
	relay := outboxrelay.New(outboxrelay.Options{Pool: wpool, Producer: producer, Routes: outboxrelay.CommerceRoutes,
		Schema: Schema, Log: log})
	// inventory.availability (plan services-split Task 11): every 500 ms, the shows whose counters or seats
	// changed → dticket.commerce.availability.v1 (one run at a time across instances: the runner's lease)
	pub := &availability.Publisher{Pool: wpool, Producer: producer, Log: log}
	runner.EveryMax(availability.LeaseName, availability.Period, availability.MaxRun, pub.Run)
	rctx, stopRelay := context.WithCancel(context.WithoutCancel(ctx))
	relayDone := make(chan struct{})
	go func() { _ = relay.Run(rctx); close(relayDone) }()
	defer func() { stopRelay(); <-relayDone }()
	runner.Every("outbox.cleanup", time.Hour, func(ctx context.Context) error {
		_, err := outboxrelay.Cleanup(ctx, wpool)
		return err
	})
	// notification (plan services-split Task 6): cmd/notification owns the ticket e-mail and /v1/admin/emails*;
	// the gateway's backup route to commerce answers 503 (emailRoutes)
	notifAdmin := emailRoutes(staffAuth(cfg.StaffAuthMode), log)
	wctx, stopWorkers := context.WithCancel(context.WithoutCancel(ctx))
	workersDone := make(chan struct{})
	go func() { _ = runner.Run(wctx); close(workersDone) }()
	defer func() { stopWorkers(); <-workersDone }()

	// per-customer rate limits on the identity Redis client (no command retry: the bucket script is not
	// idempotent; short timeouts: the limiter fails open)
	limiter := ratelimit.New(irdb, log)
	clientIP := func(r *http.Request) *string { return reqinfo.ClientIP(r, tp, false) }
	antiBot := orders.AntiBot{Turnstile: orders.TurnstileMode(cfg.CheckoutTurnstile), Risk: riskSvc, Limiter: limiter, ClientIP: clientIP}
	if antiBot.Turnstile != orders.TurnstileOff {
		if cfg.TurnstileMode == "mock" {
			antiBot.Verifier = adapters.MockTurnstileVerifier{}
		} else {
			antiBot.Verifier = adapters.NewRealTurnstileVerifier(cfg.TurnstileSecret, nil)
		}
	}
	log.Info("checkout anti-bot", "turnstile", cfg.CheckoutTurnstile, "verifier", cfg.TurnstileMode, "riskBlockScore", cfg.RiskBlockScore)

	// the buy path's customer read: commerce.customer_proj, identity's ProfileService on a miss or a stale row
	customers := &orders.ProjectionSource{Pool: pool, Profiles: identityv1.NewProfileServiceClient(icc), Log: log}
	// identity.customer.state → commerce.customer_proj (group commerce.customer-projection, blocking)
	proj, err := kafkax.NewConsumer((&orders.CustomerProjection{Pool: wpool, Log: log}).Config(cfg.KafkaBrokers).WithSecurity(cfg.KafkaSecurity))
	if err != nil {
		return fmt.Errorf("customer projection consumer: %w", err)
	}
	cpctx, stopProj := context.WithCancel(context.WithoutCancel(ctx))
	projDone := make(chan struct{})
	go func() { _ = proj.Run(cpctx); close(projDone) }()
	defer func() { stopProj(); <-projDone }()
	// catalog.event.state → commerce.sale_event / sale_show (group commerce.catalog-projection, blocking: no DLQ)
	sproj, err := kafkax.NewConsumer((&saleproj.Projection{Pool: wpool, Log: log}).Config(cfg.KafkaBrokers).WithSecurity(cfg.KafkaSecurity))
	if err != nil {
		return fmt.Errorf("catalog projection consumer: %w", err)
	}
	spctx, stopSaleProj := context.WithCancel(context.WithoutCancel(ctx))
	saleProjDone := make(chan struct{})
	go func() { _ = sproj.Run(spctx); close(saleProjDone) }()
	defer func() { stopSaleProj(); <-saleProjDone }()
	// the waiting room's session states and revocations → commerce.wr_queue / wr_revocation (group
	// commerce.wr-projection, blocking: no DLQ)
	wproj, err := kafkax.NewConsumer((&guard.WRProjection{Pool: wpool, Log: log}).Config(cfg.KafkaBrokers).WithSecurity(cfg.KafkaSecurity))
	if err != nil {
		return fmt.Errorf("waiting-room projection consumer: %w", err)
	}
	wpctx, stopWRProj := context.WithCancel(context.WithoutCancel(ctx))
	wrProjDone := make(chan struct{})
	go func() { _ = wproj.Run(wpctx); close(wrProjDone) }()
	defer func() { stopWRProj(); <-wrProjDone }()
	paySvc := payments.NewService(pool, log, providers...)
	paySvc.Risk = riskSvc
	orderSvc := orders.NewService(pool, log)
	orderSvc.Payments = paySvc
	invSvc := &invadmin.Service{Pool: pool, Log: log}
	h := api.NewServer(api.Deps{Pool: pool, Redis: rdb, Log: log,
		Orders:       orders.New(orderSvc, auth, g).WithHealth(health).WithAntiBot(antiBot).WithCustomerSource(customers),
		Payments:     payments.New(paySvc, auth).WithClientIP(tp.RequestIP).WithRateLimit(limiter).WithReturnOrigins(cfg.PaymentReturnOrigins),
		Notification: notifAdmin, Service: Schema,
		Audit: auditlog.Middleware(auditlog.HTTPOptions{ClientIP: func(r *http.Request) string {
			if ip := reqinfo.ClientIP(r, tp, false); ip != nil {
				return *ip
			}
			return ""
		}}),
		// GET /v1/shows/{id}/seats and /v1/admin/risk-flags* are commerce's (Task 11)
		Commerce: commercehttp.New(pool, staffAuth(cfg.StaffAuthMode), log).WithRisk(riskSvc)})
	// internal listener (API_INTERNAL_ADDR; tests: a free loopback port): /healthz, /readyz, /metrics.
	// Readiness: PG is fatal; Redis is reported (logged) but not fatal: rate limits fail open, the guard
	// and identity have their own Redis-down rules
	// and Kafka is reported, never fatal (the relay keeps the rows until it is back)
	ready := platformhealth.New(platformhealth.Ping("postgres", pool.Ping),
		platformhealth.Optional("redis", func(ctx context.Context) error { return rdb.Ping(ctx).Err() }),
		platformhealth.Optional("kafka", producer.Ping)).WithLog(log)
	internalAddr := testAddr(cfg.InternalAddr, ln)
	iln, err := net.Listen("tcp", internalAddr)
	if err != nil {
		return fmt.Errorf("internal listener: %w", err)
	}
	ihs := &http.Server{Handler: api.NewInternalServer(ready), ReadHeaderTimeout: 10 * time.Second}
	go func() { _ = ihs.Serve(iln) }()
	defer func() { _ = ihs.Close() }()
	log.Info("commerce internal listening", "addr", iln.Addr().String())
	// commerce gRPC (plan services-split, dticket.commerce.v1): OrderQueryService ← notification. Internal only (never published, never routed by the gateway);
	// plaintext with the header identity in dev, mTLS outside. Its grpc.health.v1 follows the same readiness.
	// SaleStateService, SaleControlService, InventoryAdminService and ReportService ← catalog (cmd/catalog)
	register := []func(grpc.ServiceRegistrar){
		func(s grpc.ServiceRegistrar) { saleproj.Register(s, pool, log) },
		func(s grpc.ServiceRegistrar) { invadmin.Register(s, invSvc) },
	}
	gs, err := commerce.NewGRPCServer(commerce.ServerOptions{Log: log, Dev: cfg.DevEnv, TLS: cfg.GRPCTLS,
		Orders: commerce.PGOrders{Pool: pool}, Register: register})
	if err != nil {
		return fmt.Errorf("grpc server: %w", err)
	}
	ready.GRPC(gs)
	go func() { _ = gs.Serve(gln) }()
	defer stopGRPC(gs, 5*time.Second)
	log.Info("commerce grpc listening", "addr", gln.Addr().String())
	if ln == nil {
		if ln, err = net.Listen("tcp", ":"+strconv.Itoa(cfg.Port)); err != nil {
			return err
		}
	}
	hs := &http.Server{Handler: h, ReadHeaderTimeout: 30 * time.Second, IdleTimeout: 72 * time.Second}
	serveErr := make(chan error, 1)
	go func() { serveErr <- hs.Serve(ln) }()
	log.Info("commerce listening", "addr", ln.Addr().String())

	select {
	case <-ctx.Done():
	case err := <-serveErr:
		return fmt.Errorf("http server: %w", err)
	}
	log.Info("commerce shutting down")
	sctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), ShutdownTimeout)
	defer cancel()
	if err := hs.Shutdown(sctx); err != nil {
		return fmt.Errorf("shutdown: %w", err)
	}
	return nil
}

// testAddr: with a test listener ln, an all-interfaces address (":9023") becomes a free loopback port; an
// address with a host (a test's own "127.0.0.1:port") is kept.
func testAddr(addr string, ln net.Listener) string {
	if ln != nil && strings.HasPrefix(addr, ":") {
		return "127.0.0.1:0"
	}
	return addr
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

// dialIdentity is commerce's one client of identity's gRPC (IDENTITY_GRPC, caller commerce): ProfileService
// (the customer_proj fallback, a retried read) and CustomerAdminService (a risk flag's block, never retried).
// Outside dev it is mTLS to the server named IDENTITY_GRPC_SERVER_NAME (default "identity", cmd/identity's
// certificate).
func dialIdentity(cfg api.Config) (*grpc.ClientConn, error) {
	o := grpcx.ClientOptions{Caller: "commerce", RetryReads: grpcx.ReadMethods(identityv1.ProfileService_ServiceDesc)}
	if cfg.GRPCTLS.Set() {
		tc, err := grpcx.ClientTLS(cfg.GRPCTLS, cfg.IdentityGRPCServerName)
		if err != nil {
			return nil, err
		}
		o.TLS = tc
	}
	cc, err := grpcx.Dial(context.Background(), cfg.IdentityGRPCAddr, o)
	if err != nil {
		return nil, fmt.Errorf("identity grpc: %w", err)
	}
	return cc, nil
}

// emailRoutes is commerce's /v1/admin/emails*: the gateway's upstream notification has commerce as backup
// server, so a request gets here only while the notification service is unreachable: a stub that answers 503
// SERVICE_UNAVAILABLE (Retry-After 1, WARN, dticket_notification_backup_hits_total) behind the staff auth,
// never a silent 404.
func emailRoutes(staff adapters.StaffAuth, log *slog.Logger) api.Module {
	return notifadmin.NewUnavailable(staff, log)
}

// Identity Redis tuning: every OTP / rate-limit call is a single small command or script.
const (
	identityRedisReadTimeout = 500 * time.Millisecond
	identityRedisDialTimeout = 250 * time.Millisecond
)

// newIdentityRedis builds the identity module's Redis client. No command retry: its scripts are not
// idempotent (failScript INCR, hitScript's limit check would see its own first run), and go-redis would
// re-run one whose reply timed out (M1). Short timeouts and one dial attempt make an outage a fast 503
// instead of ~20 s of retries (I4).
func newIdentityRedis(url, caFile string) (*redis.Client, error) {
	return platform.NewRedisNoRetry(url, platform.RedisTuning{
		ReadTimeout: identityRedisReadTimeout, DialTimeout: identityRedisDialTimeout, DialerRetries: 1, CAFile: caFile,
	})
}

// newGuardRedis builds the admission guard's own Redis client with guard.TuneRedisOptions (no command
// retry, one dial attempt, DialTimeout 80 % of the guard's Redis timeout). go-redis defaults would retry a
// refused connection for ~400 ms, past the 250 ms timeout: Redis down would be classed "slow" and answer
// 503 instead of taking the in-process / PG fallbacks.
func newGuardRedis(url, caFile string) (*redis.Client, error) {
	opt, err := platform.ParseRedisURL(url, caFile)
	if err != nil {
		return nil, err
	}
	guard.TuneRedisOptions(opt, guard.DefaultTuning().RedisTimeout)
	return redis.NewClient(opt), nil
}

// staffAuth picks the admin staff authenticator (STAFF_AUTH_MODE, validated by api.LoadConfig).
func staffAuth(mode string) adapters.StaffAuth {
	if mode == "mock" {
		return adapters.MockStaffAuth{}
	}
	return adapters.RealStaffAuth{}
}

// paymentProviders builds the gateways named in PAYMENT_METHODS (validated by api.LoadConfig: MOCK only in
// development / test, each real gateway with all its credentials).
func paymentProviders(cfg api.Config) []payments.Provider {
	var out []payments.Provider
	for _, m := range cfg.PaymentMethods {
		switch payments.Method(m) {
		case payments.MethodMock:
			out = append(out, payments.NewMock(cfg.MockSecret, cfg.PaymentPublicBaseURL))
		case payments.MethodVNPay:
			out = append(out, payments.NewVNPay(payments.VNPayConfig{TmnCode: cfg.VNPayTmnCode, HashSecret: cfg.VNPayHashSecret,
				PayURL: cfg.VNPayPayURL, APIURL: cfg.VNPayAPIURL, PublicBaseURL: cfg.PaymentPublicBaseURL}))
		case payments.MethodMoMo:
			out = append(out, payments.NewMoMo(payments.MoMoConfig{PartnerCode: cfg.MoMoPartnerCode, AccessKey: cfg.MoMoAccessKey,
				SecretKey: cfg.MoMoSecretKey, Endpoint: cfg.MoMoEndpoint, PublicBaseURL: cfg.PaymentPublicBaseURL}))
		}
	}
	return out
}
