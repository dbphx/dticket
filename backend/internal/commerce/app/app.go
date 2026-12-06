// Package app is the commerce service (plan services-split Task 12; the former monolith cmd/api): orders,
// payments, holds and the inventory, the admission guard, risk, its gRPC (SaleStateService,
// SaleControlService, InventoryAdminService, ReportService, OrderQueryService), the relay of commerce.outbox,
// the availability publisher and the projections it consumes (catalog event state, identity customer state).
// cmd/commerce runs it; cmd/api is its deprecated alias for one release.
//
// Configuration is the process environment (internal/api LoadConfig). With -envfile (dev only), the repo's
// .env.example, .env and .env.local are loaded first, precedence: process env > .env.local > .env >
// .env.example (same as cmd/queue). The database is COMMERCE_DATABASE_URL (else DATABASE_URL): role
// svc_commerce in deployments, e.g. postgres://svc_commerce:…@postgres:5432/dticket?search_path=commerce.
// Without a search_path it is set to commerce; any other is refused. The rollbacks that run another service
// here (IDENTITY_MODE, TICKETING_MODE, NOTIFICATION_MODE=inprocess, SALE_STATE_SOURCE=catalog) need the owner
// role or the ops/ grants (docs/system/operations.md).
//
// -check-projection (an audit, owner DSN): compares commerce's sale projection with catalog's tables
// (saleproj.Drift), prints the counts per kind and exits 1 when any is non-zero.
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

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/redis/go-redis/v9"
	"google.golang.org/grpc"

	eventsv1 "github.com/dticket/backend/gen/dticket/events/v1"
	identityv1 "github.com/dticket/backend/gen/dticket/identity/v1"

	"github.com/dticket/backend/internal/api"
	"github.com/dticket/backend/internal/blocklist"
	"github.com/dticket/backend/internal/catalog"
	"github.com/dticket/backend/internal/commerce"
	"github.com/dticket/backend/internal/commerce/commercehttp"
	"github.com/dticket/backend/internal/commerce/instances"
	"github.com/dticket/backend/internal/guard"
	"github.com/dticket/backend/internal/idempotency"
	"github.com/dticket/backend/internal/identity"
	invadmin "github.com/dticket/backend/internal/inventory/admin"
	"github.com/dticket/backend/internal/inventory/availability"
	"github.com/dticket/backend/internal/jobs"
	"github.com/dticket/backend/internal/mail"
	"github.com/dticket/backend/internal/notification"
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
	"github.com/dticket/backend/internal/tickets"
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
	checkProjection := flag.Bool("check-projection", false, "audit: compare commerce's sale projection with catalog's tables (owner DSN), exit 1 on drift")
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

// LoadConfig is api.LoadConfig with DatabaseURL = COMMERCE_DATABASE_URL (else DATABASE_URL), search_path
// commerce.
func LoadConfig(env map[string]string) (api.Config, error) {
	cfg, err := api.LoadConfig(env)
	if err != nil {
		return cfg, err
	}
	if u := strings.TrimSpace(env["COMMERCE_DATABASE_URL"]); u != "" {
		cfg.DatabaseURL = u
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

// runCheckProjection is -check-projection: saleproj.Drift on DATABASE_URL (the owner: it reads both schemas).
func runCheckProjection(ctx context.Context, env map[string]string, log *slog.Logger) int {
	u := env["DATABASE_URL"]
	if u == "" {
		u = "postgres://dticket:dticket@localhost:5432/dticket"
	}
	pool, err := platform.NewPGPool(ctx, u, 2, 0)
	if err != nil {
		log.Error("check-projection: postgres", "err", err.Error())
		return 2
	}
	defer pool.Close()
	d, err := saleproj.Drift(ctx, pool)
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
	pool, err := platform.NewPGPool(ctx, cfg.DatabaseURL, int32(cfg.PGMaxConns), 0)
	if err != nil {
		return fmt.Errorf("postgres: %w", err)
	}
	defer pool.Close()
	// background workers get their own pool: they never take a request's connection (07 §2)
	wpool, err := platform.NewPGPool(ctx, cfg.DatabaseURL, int32(cfg.WorkerPGMaxConns), 0)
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
	// SALE_STATE_SOURCE (plan services-split Task 10): the rows holds, orders, payments and the guard's show →
	// event lookup read: commerce's sale projection (default) or catalog's tables (the rollback)
	sale := catalog.SaleSource(cfg.SaleStateSource)
	// GUARD_QUEUE_SOURCE (plan services-split Task 14): the guard's PG reads of the waiting room (Resolve, the
	// Redis-down fallbacks): commerce.wr_queue / wr_revocation (default) or the waiting room's tables (the rollback)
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
	g := guard.New(guard.Deps{Redis: grdb, Pool: pool, JwksURL: cfg.WrJwksURL, TaskCount: replicas.Count, Log: log,
		SaleFromCatalog: !sale.Projection(), QueueSource: cfg.GuardQueueSource})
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
	// the identity Redis client (rate limits, risk; identity itself in the inprocess rollback): short
	// timeouts, no command retry (I4, M1)
	irdb, err := newIdentityRedis(cfg.RedisURL, cfg.RedisCAFile)
	if err != nil {
		return fmt.Errorf("identity redis: %w", err)
	}
	defer irdb.Close()
	// identity (plan services-split Task 8). remote (default): cmd/identity owns /v1/auth/*, /v1/me and /dev/*;
	// buyer tokens are verified against its JWKS (cached: max-age 5 min, an unknown kid refetches at most once
	// per 30 s, stale-if-error 1 h; no per-request call to identity) and the blocklist's locked set comes from
	// commerce.customer_proj. inprocess (the rollback): the api runs identity on its own pool (search_path
	// identity), with its in-process keys and identity's table as the locked set.
	var (
		id      *identity.Module
		ipool   *pgxpool.Pool
		auth    *api.BuyerAuth
		blocked *blocklist.Checker
	)
	if cfg.IdentityMode == "inprocess" {
		signer, err := newSigner(cfg, log)
		if err != nil {
			return err
		}
		iurl, err := platform.WithSearchPath(cfg.DatabaseURL, identity.Schema)
		if err != nil {
			return fmt.Errorf("DATABASE_URL: %w", err)
		}
		if ipool, err = platform.NewPGPool(ctx, iurl, int32(cfg.PGMaxConns), 0); err != nil {
			return fmt.Errorf("postgres (identity): %w", err)
		}
		defer ipool.Close()
		id = identity.New(identity.Options{Pool: ipool, Redis: irdb, Log: log, Signer: signer, Pepper: cfg.OtpPepper,
			Dev: cfg.IdentityDev, CookieInsecure: cfg.CookieInsecure, OtpMode: cfg.OtpMode, TrustProxy: tp})
		auth = api.NewBuyerAuth(api.BuyerAuthOptions{Issuer: cfg.IdentityIssuer, Audience: cfg.IdentityAudience, Keys: id.Keys, Log: log})
		blocked = blocklist.New(blocklist.Options{Redis: irdb, Source: blocklist.TableSource{Pool: ipool}, Log: log})
	} else {
		auth = api.NewRemoteBuyerAuth(cfg.IdentityJwksURL, cfg.IdentityIssuer, cfg.IdentityAudience, log)
		blocked = blocklist.New(blocklist.Options{Redis: irdb, Source: blocklist.ProjectionSource{Pool: pool}, Log: log})
	}
	// an admin block holds at once (Redis marker, identity client: short timeouts, no retry) and survives a
	// Redis data loss (the locked set, refreshed every 2 s; round 5 I5)
	bctx, stopBlocked := context.WithCancel(context.WithoutCancel(ctx))
	defer stopBlocked()
	go blocked.Run(bctx)
	auth.SetBlocked(blocked.Blocked)
	if id != nil {
		id.WithAuth(auth.Middleware) // GET/PATCH /v1/me (the buyer's profile)
	}
	log.Info("identity", "mode", cfg.IdentityMode, "jwks", cfg.IdentityJwksURL, "grpc", cfg.IdentityGRPCAddr)

	// the gRPC listener first: identity's client (the customer_proj fallback, a risk flag's block) dials this
	// process's own server in the inprocess rollback when IDENTITY_GRPC is unset
	grpcAddr := testAddr(cfg.GRPCAddr, ln)
	gln, err := net.Listen("tcp", grpcAddr)
	if err != nil {
		return fmt.Errorf("grpc listener: %w", err)
	}
	defer func() { _ = gln.Close() }()
	icc, err := dialIdentity(cfg, gln.Addr())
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
	payWorker.Sale = sale
	payWorker.UnconfirmedAfter = cfg.PaymentUnconfirmedAfter // PAYMENT_UNCONFIRMED incidents (GO-API-127)
	// checkout anti-bot (07 §8.1): flags and score (risk). The score read and the backoffice use the request
	// pool; evaluations (async after commit, drained at shutdown) get their own small pool, capped in flight
	// at its size, so they never compete with hold expiry / payment queries on the worker pool
	rpool, err := platform.NewPGPool(ctx, cfg.DatabaseURL, int32(cfg.RiskPGMaxConns), 0)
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
	orderWorker.Sale = sale
	orderWorker.Payments = payWorker // hold expiry step (1): query PENDING attempts first
	// hold.expire, inventory.sweeper, orders.cancel_show (closing the orders of a show / event cancel, queued by
	// commerce's SaleStateService)
	orderWorker.Register(runner)
	// ticketing (plan services-split Task 5): TICKETING_MODE=service (default) leaves it to cmd/ticketing
	// (order.paid on Kafka); inprocess (the rollback) queues tickets.issue in the ticketing schema with PAID
	// and runs ticketing below.
	ticketsInProcess := cfg.TicketingMode == "inprocess"
	payWorker.TicketsInProcess = ticketsInProcess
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
	// notification (plan services-split Task 6): NOTIFICATION_MODE=service (default) leaves the ticket e-mail
	// and /v1/admin/emails* to cmd/notification; inprocess (the rollback) runs them here, on the notification
	// schema (owner pool with search_path=notification: unqualified email_message / job / inbox / audit_log
	// are notification's), with the order status read locally (commerce.PGOrders).
	var npool *pgxpool.Pool
	if cfg.NotificationMode == "inprocess" {
		sender, err := mailSender(cfg, log)
		if err != nil {
			return err
		}
		nurl, err := platform.WithSearchPath(cfg.DatabaseURL, notification.Schema)
		if err != nil {
			return fmt.Errorf("DATABASE_URL: %w", err)
		}
		if npool, err = platform.NewPGPool(ctx, nurl, 4, 0); err != nil {
			return fmt.Errorf("postgres (notification): %w", err)
		}
		defer npool.Close()
		nctx, stopNotif := context.WithCancel(context.WithoutCancel(ctx))
		notifDone := make(chan struct{})
		go func() {
			_ = notification.Run(nctx, notification.RunOptions{Pool: npool, Brokers: cfg.KafkaBrokers, KafkaSecurity: cfg.KafkaSecurity, Sender: sender, Log: log,
				WebBaseURL: cfg.WebBaseURL})
			close(notifDone)
		}()
		defer func() { stopNotif(); <-notifDone }()
	}
	notifAdmin := emailRoutes(cfg.NotificationMode, npool, staffAuth(cfg.StaffAuthMode), commerce.PGOrders{Pool: pool}, log)
	if ticketsInProcess {
		turl, err := platform.WithSearchPath(cfg.DatabaseURL, tickets.Schema)
		if err != nil {
			return fmt.Errorf("DATABASE_URL: %w", err)
		}
		tpool, err := platform.NewPGPool(ctx, turl, 4, 0)
		if err != nil {
			return fmt.Errorf("postgres (ticketing): %w", err)
		}
		defer tpool.Close()
		var onIssued tickets.IssuedHook
		if cfg.NotificationMode == "inprocess" { // the e-mail in the issuing tx: no Kafka on the way
			onIssued = func(ctx context.Context, tx pgx.Tx, ev *eventsv1.TicketsIssued) error {
				return mail.ApplyIssued(ctx, tx, ev, time.Now(), log, cfg.WebBaseURL)
			}
		}
		tctx, stopTicketing := context.WithCancel(context.WithoutCancel(ctx))
		ticketingDone := make(chan struct{})
		go func() {
			if err := tickets.Run(tctx, tickets.RunOptions{Pool: tpool, Brokers: cfg.KafkaBrokers, KafkaSecurity: cfg.KafkaSecurity, Producer: producer, Log: log,
				OnIssued: onIssued, Signer: cfg.TicketSigner, Dev: cfg.DevEnv}); err != nil {
				log.Error("ticketing (inprocess) stopped: no tickets are issued", "alert", "P1", "err", err.Error())
			}
			close(ticketingDone)
		}()
		defer func() { stopTicketing(); <-ticketingDone }()
	}
	log.Info("ticketing", "mode", cfg.TicketingMode, "notification", cfg.NotificationMode)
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

	customers := customerSource(cfg, pool, icc, log)
	// identity.customer.state → commerce.customer_proj (group commerce.customer-projection, blocking), in
	// either CUSTOMER_SOURCE mode, so that a flip back to projection finds it current
	proj, err := kafkax.NewConsumer((&orders.CustomerProjection{Pool: wpool, Log: log}).Config(cfg.KafkaBrokers).WithSecurity(cfg.KafkaSecurity))
	if err != nil {
		return fmt.Errorf("customer projection consumer: %w", err)
	}
	cpctx, stopProj := context.WithCancel(context.WithoutCancel(ctx))
	projDone := make(chan struct{})
	go func() { _ = proj.Run(cpctx); close(projDone) }()
	defer func() { stopProj(); <-projDone }()
	log.Info("customer source", "mode", cfg.CustomerSource, "identity_grpc", identityTarget(cfg, gln.Addr()))
	// catalog.event.state → commerce.sale_event / sale_show (group commerce.catalog-projection, blocking: no DLQ)
	sproj, err := kafkax.NewConsumer((&saleproj.Projection{Pool: wpool, Log: log}).Config(cfg.KafkaBrokers).WithSecurity(cfg.KafkaSecurity))
	if err != nil {
		return fmt.Errorf("catalog projection consumer: %w", err)
	}
	spctx, stopSaleProj := context.WithCancel(context.WithoutCancel(ctx))
	saleProjDone := make(chan struct{})
	go func() { _ = sproj.Run(spctx); close(saleProjDone) }()
	defer func() { stopSaleProj(); <-saleProjDone }()
	log.Info("sale state source", "mode", cfg.SaleStateSource)
	// the waiting room's session states and revocations → commerce.wr_queue / wr_revocation (group
	// commerce.wr-projection, blocking: no DLQ), in either GUARD_QUEUE_SOURCE mode, so that a flip back to
	// projection finds it current
	wproj, err := kafkax.NewConsumer((&guard.WRProjection{Pool: wpool, Log: log}).Config(cfg.KafkaBrokers).WithSecurity(cfg.KafkaSecurity))
	if err != nil {
		return fmt.Errorf("waiting-room projection consumer: %w", err)
	}
	wpctx, stopWRProj := context.WithCancel(context.WithoutCancel(ctx))
	wrProjDone := make(chan struct{})
	go func() { _ = wproj.Run(wpctx); close(wrProjDone) }()
	defer func() { stopWRProj(); <-wrProjDone }()
	log.Info("guard queue source", "mode", cfg.GuardQueueSource)
	if cfg.IdentityMode == "inprocess" {
		// identity.outbox → Kafka (identity.customer.state), as cmd/identity's relay does: one leader per
		// schema (periodic_lease in identity), so a cmd/identity left running would share the work, not double it
		irelay := outboxrelay.New(outboxrelay.Options{Pool: ipool, Producer: producer, Routes: outboxrelay.IdentityRoutes,
			Schema: identity.Schema, Log: log})
		irctx, stopIRelay := context.WithCancel(context.WithoutCancel(ctx))
		irelayDone := make(chan struct{})
		go func() { _ = irelay.Run(irctx); close(irelayDone) }()
		defer func() { stopIRelay(); <-irelayDone }()
		go func() { // identity.outbox retention (cmd/identity's hourly cleanup)
			t := time.NewTicker(time.Hour)
			defer t.Stop()
			for {
				select {
				case <-irctx.Done():
					return
				case <-t.C:
					if _, err := outboxrelay.Cleanup(irctx, ipool); err != nil && irctx.Err() == nil {
						log.Warn("identity outbox cleanup failed", "err", err.Error())
					}
				}
			}
		}()
	}

	paySvc := payments.NewService(pool, log, providers...)
	paySvc.Sale = sale
	paySvc.Risk = riskSvc
	paySvc.TicketsInProcess = ticketsInProcess
	orderSvc := orders.NewService(pool, log)
	orderSvc.Sale = sale
	orderSvc.Payments = paySvc
	invSvc := &invadmin.Service{Pool: pool, Log: log}
	var idModule api.Module
	if id != nil {
		idModule = id
	}
	h := api.NewServer(api.Deps{Pool: pool, Redis: rdb, Log: log, Identity: idModule,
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
	// commerce gRPC (plan services-split, dticket.commerce.v1): OrderQueryService ← notification; in the
	// IDENTITY_MODE=inprocess rollback also identity's ProfileService and CustomerAdminService (the queue's
	// IDENTITY_GRPC then names this port). Internal only (never published, never routed by the gateway);
	// plaintext with the header identity in dev, mTLS outside. Its grpc.health.v1 follows the same readiness.
	// SaleStateService, SaleControlService, InventoryAdminService and ReportService ← catalog (cmd/catalog)
	register := []func(grpc.ServiceRegistrar){
		func(s grpc.ServiceRegistrar) { saleproj.Register(s, pool, log) },
		func(s grpc.ServiceRegistrar) { invadmin.Register(s, invSvc) },
	}
	if ipool != nil {
		admin := &identity.Admin{Pool: ipool, Redis: irdb, Log: log}
		register = append(register, func(s grpc.ServiceRegistrar) { identity.RegisterServices(s, admin) })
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

// identityTarget is identity's gRPC address: IDENTITY_GRPC, else (the inprocess rollback) this process's own
// gRPC listener, dialled on loopback.
func identityTarget(cfg api.Config, own net.Addr) string {
	if cfg.IdentityGRPCAddr != "" {
		return cfg.IdentityGRPCAddr
	}
	_, port, _ := net.SplitHostPort(own.String())
	return net.JoinHostPort("127.0.0.1", port)
}

// dialIdentity is the api's one client of identity's gRPC (caller commerce): ProfileService (the
// customer_proj fallback, a retried read) and CustomerAdminService (a risk flag's block, never retried).
// Outside dev it is mTLS to the server named IDENTITY_GRPC_SERVER_NAME (default "identity", cmd/identity's
// certificate; "commerce" when it dials its own server in the inprocess rollback).
func dialIdentity(cfg api.Config, own net.Addr) (*grpc.ClientConn, error) {
	o := grpcx.ClientOptions{Caller: "commerce", RetryReads: grpcx.ReadMethods(identityv1.ProfileService_ServiceDesc)}
	if cfg.GRPCTLS.Set() {
		tc, err := grpcx.ClientTLS(cfg.GRPCTLS, cfg.IdentityGRPCServerName)
		if err != nil {
			return nil, err
		}
		o.TLS = tc
	}
	cc, err := grpcx.Dial(context.Background(), identityTarget(cfg, own), o)
	if err != nil {
		return nil, fmt.Errorf("identity grpc: %w", err)
	}
	return cc, nil
}

// customerSource is the buy path's customer read (CUSTOMER_SOURCE): the projection with identity's
// ProfileService as its miss / stale fallback (ProfileTimeout, retried on UNAVAILABLE inside it), or
// identity's table (the rollback, identity.customer; ops/grant-identity-to-commerce.sql for a non-owner role).
func customerSource(cfg api.Config, pool *pgxpool.Pool, icc *grpc.ClientConn, log *slog.Logger) orders.CustomerSource {
	if cfg.CustomerSource == "table" {
		return orders.TableSource{Pool: pool}
	}
	return &orders.ProjectionSource{Pool: pool, Profiles: identityv1.NewProfileServiceClient(icc), Log: log}
}

// emailRoutes is the api's /v1/admin/emails*. inprocess (the rollback): the real routes on npool (search_path
// notification). service: the gateway's upstream notification has the api as backup server, so a request gets
// here only while the notification service is unreachable: a stub that answers 503 SERVICE_UNAVAILABLE
// (Retry-After 1, WARN, dticket_notification_backup_hits_total) behind the staff auth, never a silent 404.
func emailRoutes(mode string, npool *pgxpool.Pool, staff adapters.StaffAuth, orders notifadmin.OrderSource, log *slog.Logger) api.Module {
	if mode == "inprocess" {
		return notifadmin.New(npool, staff, orders, log)
	}
	return notifadmin.NewUnavailable(staff, log)
}

// mailSender is the ticket e-mail's delivery: over SMTP when SMTP_HOST is set, else kept as LOGGED.
func mailSender(cfg api.Config, log *slog.Logger) (mail.Sender, error) {
	if cfg.SMTPHost == "" {
		log.Warn("ticket e-mail not sent: SMTP_HOST unset, messages are kept as LOGGED")
		return mail.LogSender{Log: log}, nil
	}
	s, err := mail.NewSMTPSender(mail.SMTPConfig{Host: cfg.SMTPHost, Port: cfg.SMTPPort, User: cfg.SMTPUser,
		Password: cfg.SMTPPassword, From: cfg.SMTPFrom})
	if err != nil {
		return nil, err
	}
	log.Info("ticket e-mail over SMTP", "host", cfg.SMTPHost, "port", cfg.SMTPPort, "auth", cfg.SMTPUser != "")
	return s, nil
}

// newSigner loads IDENTITY_PRIVATE_JWK; without it (dev / test only, LoadConfig enforces that) the key is
// generated per boot, so tokens die with the process.
func newSigner(cfg api.Config, log *slog.Logger) (*identity.Signer, error) {
	if cfg.PrivateJWK != "" {
		return identity.NewSigner(cfg.PrivateJWK, cfg.Kid, cfg.IdentityIssuer, cfg.IdentityAudience)
	}
	log.Warn("IDENTITY_PRIVATE_JWK unset: using an ephemeral signing key (dev only; run pnpm keys:dev)")
	return identity.GenerateSigner(cfg.Kid, cfg.IdentityIssuer, cfg.IdentityAudience)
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
