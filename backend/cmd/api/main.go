// Command api is the dticket HTTP API process. Configuration is the process environment (internal/api
// LoadConfig). With -envfile (dev only), the repo's .env.example, .env and .env.local are loaded first,
// precedence: process env > .env.local > .env > .env.example (same as cmd/queue).
package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"github.com/dticket/backend/internal/blocklist"
	"github.com/dticket/backend/internal/catalogadmin"
	"github.com/dticket/backend/internal/wr/adapters"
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
	"github.com/dticket/backend/internal/catalog"
	"github.com/dticket/backend/internal/commerce"
	"github.com/dticket/backend/internal/guard"
	"github.com/dticket/backend/internal/idempotency"
	"github.com/dticket/backend/internal/identity"
	"github.com/dticket/backend/internal/jobs"
	"github.com/dticket/backend/internal/mail"
	"github.com/dticket/backend/internal/media"
	"github.com/dticket/backend/internal/notification"
	notifadmin "github.com/dticket/backend/internal/notification/admin"
	"github.com/dticket/backend/internal/orders"
	"github.com/dticket/backend/internal/payments"
	"github.com/dticket/backend/internal/platform"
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
	"github.com/dticket/backend/internal/wr/apihealth"
)

// ShutdownTimeout bounds the http drain.
const ShutdownTimeout = 15 * time.Second

func main() {
	envfile := flag.Bool("envfile", false, "dev: load <root>/.env.example, .env, .env.local (process env wins)")
	root := flag.String("root", "", "repo root for -envfile (default: nearest ancestor of the cwd with .env.example)")
	healthcheck := flag.Bool("healthcheck", false, "GET this host's API_PORT /healthz; exit 0 on 2xx (container HEALTHCHECK)")
	flag.Parse()

	if *envfile {
		if err := loadEnvFiles(*root); err != nil {
			fmt.Fprintln(os.Stderr, "[api] env files:", err)
			os.Exit(1)
		}
	}
	env := environ()
	if *healthcheck {
		if err := platform.Healthcheck(platform.LocalHealthURL(env, 4020, "/healthz", "API_PORT", "API_STUB_PORT"), 2*time.Second); err != nil {
			fmt.Fprintln(os.Stderr, "[api] unhealthy:", err)
			os.Exit(1)
		}
		os.Exit(0)
	}
	log := platform.NewLogger(env["LOG_LEVEL"])
	slog.SetDefault(log)
	cfg, err := api.LoadConfig(env)
	if err != nil {
		log.Error("invalid configuration", "err", err.Error())
		os.Exit(1)
	}
	ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGTERM, syscall.SIGINT)
	defer stop()
	if err := run(ctx, cfg, log, nil); err != nil {
		log.Error("api failed", "err", err.Error())
		os.Exit(1)
	}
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

// run connects PG and Redis, serves until ctx is done, then drains. ln overrides the listen address (tests).
func run(ctx context.Context, cfg api.Config, log *slog.Logger, ln net.Listener) error {
	// OTLP export only when OTEL_EXPORTER_OTLP_ENDPOINT is set; else traceparent propagation only
	shutdownTracing, err := tracing.Init(ctx, "api")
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
	rdb, err := platform.NewRedis(cfg.RedisURL)
	if err != nil {
		return fmt.Errorf("redis: %w", err)
	}
	defer rdb.Close()

	// the guard gets its own Redis client, tuned for its down / slow split (B1, guard.TuneRedisOptions)
	grdb, err := newGuardRedis(cfg.RedisURL)
	if err != nil {
		return fmt.Errorf("guard redis: %w", err)
	}
	defer grdb.Close()
	g := guard.New(guard.Deps{Redis: grdb, Pool: pool, JwksURL: cfg.WrJwksURL, ApiTaskCount: cfg.ApiTaskCount, Log: log})
	signer, err := newSigner(cfg, log)
	if err != nil {
		return err
	}
	tp, err := proxyaddr.New(&cfg.TrustProxyHops, cfg.TrustProxyCIDRs)
	if err != nil {
		return err
	}
	// identity gets its own Redis client: short timeouts, no command retry (I4, M1)
	irdb, err := newIdentityRedis(cfg.RedisURL)
	if err != nil {
		return fmt.Errorf("identity redis: %w", err)
	}
	defer irdb.Close()
	id := identity.New(identity.Options{Pool: pool, Redis: irdb, Log: log, Signer: signer, Pepper: cfg.OtpPepper,
		Dev: cfg.IdentityDev, CookieInsecure: cfg.CookieInsecure, OtpMode: cfg.OtpMode, TrustProxy: tp})
	// buyer access tokens are this process's own: verified against the in-process key, no JWKS fetch
	// an admin block holds at once (Redis marker, identity client: short timeouts, no retry) and survives a
	// Redis data loss (the locked set from PG, refreshed every 2 s; round 5 I5)
	blocked := blocklist.New(blocklist.Options{Redis: irdb, Pool: pool, Log: log})
	bctx, stopBlocked := context.WithCancel(context.WithoutCancel(ctx))
	defer stopBlocked()
	go blocked.Run(bctx)
	auth := api.NewBuyerAuth(api.BuyerAuthOptions{Issuer: cfg.IdentityIssuer, Audience: cfg.IdentityAudience, Keys: id.Keys, Log: log,
		Blocked: blocked.Blocked})
	id.WithAuth(auth.Middleware) // GET/PATCH /v1/me (the buyer's profile)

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
	// checkout anti-bot (07 §8.1): flags and score (risk). The score read and the backoffice use the request
	// pool; evaluations (async after commit, drained at shutdown) get their own small pool, capped in flight
	// at its size, so they never compete with hold expiry / payment queries on the worker pool
	rpool, err := platform.NewPGPool(ctx, cfg.DatabaseURL, int32(cfg.RiskPGMaxConns), 0)
	if err != nil {
		return fmt.Errorf("postgres (risk): %w", err)
	}
	defer rpool.Close()
	riskSvc := risk.NewService(risk.Options{Pool: pool, EvalPool: rpool, Redis: irdb, Log: log, BlockScore: cfg.RiskBlockScore,
		MaxInFlight: cfg.RiskPGMaxConns})
	defer riskSvc.Wait()
	payWorker.Risk = riskSvc // PAYMENT_FANOUT when the query worker makes an order PAID
	// payment.query, refund.execute, payments.reconcile (daily after 03:00 ICT), inventory.invariants (hourly)
	payWorker.Register(runner)
	orderWorker := orders.NewService(wpool, log)
	orderWorker.Payments = payWorker // hold expiry step (1): query PENDING attempts first
	orderWorker.Register(runner)     // hold.expire, inventory.sweeper, orders.cancel (show / event cancel consumer)
	// ticketing (plan services-split Task 5): TICKETING_MODE=service (default) leaves it to cmd/ticketing
	// (order.paid on Kafka); inprocess (the rollback) queues tickets.issue in the ticketing schema with PAID
	// and runs ticketing below. Either way the legacy tickets.issue jobs of an older api are handed over.
	ticketsInProcess := cfg.TicketingMode == "inprocess"
	payWorker.TicketsInProcess = ticketsInProcess
	runner.Every("tickets.adopt_legacy", 30*time.Second, func(ctx context.Context) error {
		_, err := payments.AdoptLegacyTicketJobs(ctx, wpool, log)
		return err
	})
	// cover images (01 §1.6): media.process re-encodes uploads; without S3 settings the upload routes answer 503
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
	idemStore := idempotency.NewStore(wpool)
	runner.Every("idempotency.cleanup", time.Hour, func(ctx context.Context) error {
		_, err := idemStore.DeleteExpired(ctx)
		return err
	})
	// risk_checkout_event only feeds the fan-out windows (≤ 24 h)
	runner.Every("risk.cleanup", time.Hour, func(ctx context.Context) error {
		_, err := riskSvc.CleanupCheckoutEvents(ctx)
		return err
	})
	// outbox → Kafka (plan services-split, "Outbox and relay"): the relay is the only producer and runs beside
	// the request path, never on it. Kafka down: the api serves as before, rows stay pending
	// (dticket_outbox_pending) and drain once it is back. The producer does not connect until it publishes.
	producer, err := kafkax.NewProducer(kafkax.ProducerConfig{Brokers: cfg.KafkaBrokers, ClientID: "api-outbox-relay", Log: log})
	if err != nil {
		return fmt.Errorf("kafka producer: %w", err)
	}
	defer producer.Close()
	relay := outboxrelay.New(outboxrelay.Options{Pool: wpool, Producer: producer, Routes: outboxrelay.CommerceCatalogRoutes,
		Schema: "public", Log: log})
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
			_ = notification.Run(nctx, notification.RunOptions{Pool: npool, Brokers: cfg.KafkaBrokers, Sender: sender, Log: log})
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
				return mail.ApplyIssued(ctx, tx, ev, time.Now(), log)
			}
		}
		tctx, stopTicketing := context.WithCancel(context.WithoutCancel(ctx))
		ticketingDone := make(chan struct{})
		go func() {
			_ = tickets.Run(tctx, tickets.RunOptions{Pool: tpool, Brokers: cfg.KafkaBrokers, Producer: producer, Log: log,
				OnIssued: onIssued})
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

	// the gRPC listener first: the buy path's identity client (CUSTOMER_SOURCE=projection, fallback) dials this
	// process's own server while identity runs in the api (IDENTITY_GRPC_ADDR unset)
	grpcAddr := cfg.GRPCAddr
	if ln != nil {
		grpcAddr = "127.0.0.1:0"
	}
	gln, err := net.Listen("tcp", grpcAddr)
	if err != nil {
		return fmt.Errorf("grpc listener: %w", err)
	}
	defer func() { _ = gln.Close() }()
	customers, closeCustomers, err := customerSource(cfg, pool, gln.Addr(), log)
	if err != nil {
		return err
	}
	defer closeCustomers()
	// identity.customer.state → commerce.customer_proj (group commerce.customer-projection, blocking), in
	// either CUSTOMER_SOURCE mode, so that a flip back to projection finds it current
	proj, err := kafkax.NewConsumer((&orders.CustomerProjection{Pool: wpool, Log: log}).Config(cfg.KafkaBrokers))
	if err != nil {
		return fmt.Errorf("customer projection consumer: %w", err)
	}
	cpctx, stopProj := context.WithCancel(context.WithoutCancel(ctx))
	projDone := make(chan struct{})
	go func() { _ = proj.Run(cpctx); close(projDone) }()
	defer func() { stopProj(); <-projDone }()
	log.Info("customer source", "mode", cfg.CustomerSource, "identity_grpc", identityTarget(cfg, gln.Addr()))

	paySvc := payments.NewService(pool, log, providers...)
	paySvc.Risk = riskSvc
	paySvc.TicketsInProcess = ticketsInProcess
	orderSvc := orders.NewService(pool, log)
	orderSvc.Payments = paySvc
	admin := catalogadmin.New(catalogadmin.NewRepo(pool).WithMediaBase(cfg.MediaPublicBaseURL), staffAuth(cfg.StaffAuthMode), log).
		WithRisk(riskSvc)
	if store != nil {
		admin.WithMedia(media.NewService(pool, store, cfg.MediaPublicBaseURL, log))
	}
	h := api.NewServer(api.Deps{Pool: pool, Redis: rdb, Log: log, Identity: id,
		Catalog:  catalog.New(catalog.NewRepo(pool).WithMediaBase(cfg.MediaPublicBaseURL), log),
		Orders:   orders.New(orderSvc, auth, g).WithHealth(health).WithAntiBot(antiBot).WithCustomerSource(customers),
		Payments: payments.New(paySvc, auth).WithClientIP(tp.RequestIP).WithRateLimit(limiter),
		// staff event management; mock staff auth (X-Dev-Staff) only in dev (LoadConfig), real = 401 until spec 04
		Admin:        admin,
		Notification: notifAdmin})
	// internal listener (API_INTERNAL_ADDR; tests: a free loopback port): /healthz, /readyz, /metrics.
	// Readiness: PG is fatal; Redis is reported (logged) but not fatal: rate limits fail open, the guard
	// and identity have their own Redis-down rules
	// and Kafka is reported, never fatal (the relay keeps the rows until it is back)
	ready := platformhealth.New(platformhealth.Ping("postgres", pool.Ping),
		platformhealth.Optional("redis", func(ctx context.Context) error { return rdb.Ping(ctx).Err() }),
		platformhealth.Optional("kafka", producer.Ping)).WithLog(log)
	internalAddr := cfg.InternalAddr
	if ln != nil {
		internalAddr = "127.0.0.1:0"
	}
	iln, err := net.Listen("tcp", internalAddr)
	if err != nil {
		return fmt.Errorf("internal listener: %w", err)
	}
	ihs := &http.Server{Handler: api.NewInternalServer(ready), ReadHeaderTimeout: 10 * time.Second}
	go func() { _ = ihs.Serve(iln) }()
	defer func() { _ = ihs.Close() }()
	log.Info("api internal listening", "addr", iln.Addr().String())
	// commerce gRPC (plan services-split, dticket.commerce.v1): OrderQueryService ← notification; and, while
	// identity runs in the api (Task 8 moves it to cmd/identity), identity's ProfileService ← commerce, ….
	// Internal only (never published, never routed by the gateway); plaintext with the header identity in
	// dev, mTLS outside. Its grpc.health.v1 follows the same readiness.
	gs, err := commerce.NewGRPCServer(commerce.ServerOptions{Log: log, Dev: cfg.DevEnv, TLS: cfg.GRPCTLS,
		Orders:   commerce.PGOrders{Pool: pool},
		Register: []func(grpc.ServiceRegistrar){func(s grpc.ServiceRegistrar) { identity.RegisterProfileService(s, pool) }}})
	if err != nil {
		return fmt.Errorf("grpc server: %w", err)
	}
	ready.GRPC(gs)
	go func() { _ = gs.Serve(gln) }()
	defer stopGRPC(gs, 5*time.Second)
	log.Info("api grpc listening", "addr", gln.Addr().String())
	if ln == nil {
		if ln, err = net.Listen("tcp", ":"+strconv.Itoa(cfg.Port)); err != nil {
			return err
		}
	}
	hs := &http.Server{Handler: h, ReadHeaderTimeout: 30 * time.Second, IdleTimeout: 72 * time.Second}
	serveErr := make(chan error, 1)
	go func() { serveErr <- hs.Serve(ln) }()
	log.Info("api listening", "addr", ln.Addr().String())

	select {
	case <-ctx.Done():
	case err := <-serveErr:
		return fmt.Errorf("http server: %w", err)
	}
	log.Info("api shutting down")
	sctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), ShutdownTimeout)
	defer cancel()
	if err := hs.Shutdown(sctx); err != nil {
		return fmt.Errorf("shutdown: %w", err)
	}
	return nil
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

// identityTarget is identity's gRPC address: IDENTITY_GRPC_ADDR, else this process's own gRPC listener
// (ProfileService registered on it while identity runs in the api), dialled on loopback.
func identityTarget(cfg api.Config, own net.Addr) string {
	if cfg.IdentityGRPCAddr != "" {
		return cfg.IdentityGRPCAddr
	}
	_, port, _ := net.SplitHostPort(own.String())
	return net.JoinHostPort("127.0.0.1", port)
}

// customerSource is the buy path's customer read (CUSTOMER_SOURCE): the projection with identity's
// ProfileService as its miss / stale fallback (caller commerce, ProfileTimeout, retried on UNAVAILABLE inside
// it), or the identity table (rollback). The commerce side talks to identity only through this client.
func customerSource(cfg api.Config, pool *pgxpool.Pool, own net.Addr, log *slog.Logger) (orders.CustomerSource, func(), error) {
	if cfg.CustomerSource == "table" {
		return orders.TableSource{Pool: pool}, func() {}, nil
	}
	o := grpcx.ClientOptions{Caller: "commerce", RetryReads: grpcx.ReadMethods(identityv1.ProfileService_ServiceDesc)}
	if cfg.GRPCTLS.Set() {
		// the api's own server presents the commerce certificate until identity has its own (Task 8)
		name := "commerce"
		if cfg.IdentityGRPCAddr != "" {
			name = "identity"
		}
		tc, err := grpcx.ClientTLS(cfg.GRPCTLS, name)
		if err != nil {
			return nil, nil, err
		}
		o.TLS = tc
	}
	cc, err := grpcx.Dial(context.Background(), identityTarget(cfg, own), o)
	if err != nil {
		return nil, nil, fmt.Errorf("identity grpc: %w", err)
	}
	src := &orders.ProjectionSource{Pool: pool, Profiles: identityv1.NewProfileServiceClient(cc), Log: log}
	return src, func() { _ = cc.Close() }, nil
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
func newIdentityRedis(url string) (*redis.Client, error) {
	return platform.NewRedisNoRetry(url, platform.RedisTuning{
		ReadTimeout: identityRedisReadTimeout, DialTimeout: identityRedisDialTimeout, DialerRetries: 1,
	})
}

// newGuardRedis builds the admission guard's own Redis client with guard.TuneRedisOptions (no command
// retry, one dial attempt, DialTimeout 80 % of the guard's Redis timeout). go-redis defaults would retry a
// refused connection for ~400 ms, past the 250 ms timeout: Redis down would be classed "slow" and answer
// 503 instead of taking the in-process / PG fallbacks.
func newGuardRedis(url string) (*redis.Client, error) {
	opt, err := redis.ParseURL(url)
	if err != nil {
		return nil, fmt.Errorf("parse redis url: %w", err)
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
