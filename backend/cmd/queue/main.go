// Command queue is the waiting-room process: WR_ROLE=http (queue-http,
// the public /wr/v1 API, internal and admin routes) or WR_ROLE=controller (the tick loop). Spec 06 §3.
//
// Configuration is the process environment (internal/wr/config). With -envfile (dev only), the repo's
// .env.example, .env and .env.local are loaded first with the TS dev scripts' precedence (node
// --env-file-if-exists in that order): process env > .env.local > .env > .env.example. The repo root is -root, or else the nearest ancestor of the working directory that holds
// .env.example.
//
// SIGTERM / SIGINT: the http role stops accepting and drains (http.Server.Shutdown, at most
// HTTPDrainTimeout), then flushes the TicketWriter and the flag recorder (httpapi.Server.Close); the controller stops its loop, jobs and
// sidecars (Controller.Stop). Everything must finish within ShutdownTimeout or the process exits 1.
package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"github.com/dticket/backend/internal/blocklist"
	"log/slog"
	"net"
	"net/http"
	"os"
	"os/signal"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/redis/go-redis/v9"
	"google.golang.org/grpc"

	identityv1 "github.com/dticket/backend/gen/dticket/identity/v1"

	"github.com/dticket/backend/internal/platform"
	"github.com/dticket/backend/internal/platform/auditlog"
	"github.com/dticket/backend/internal/platform/grpcx"
	"github.com/dticket/backend/internal/platform/health"
	"github.com/dticket/backend/internal/platform/kafkax"
	"github.com/dticket/backend/internal/platform/metrics"
	"github.com/dticket/backend/internal/platform/outboxrelay"
	"github.com/dticket/backend/internal/platform/tracing"
	"github.com/dticket/backend/internal/wr/adapters"
	wradmin "github.com/dticket/backend/internal/wr/admin"
	"github.com/dticket/backend/internal/wr/apihealth"
	"github.com/dticket/backend/internal/wr/config"
	"github.com/dticket/backend/internal/wr/controller"
	"github.com/dticket/backend/internal/wr/httpapi"
	"github.com/dticket/backend/internal/wr/pg"
	"github.com/dticket/backend/internal/wr/store"
)

// ShutdownTimeout is the whole shutdown budget (TS SHUTDOWN_TIMEOUT_MS).
const ShutdownTimeout = 15 * time.Second

// HTTPDrainTimeout is the part of ShutdownTimeout http.Server.Shutdown may use; the final flush gets the rest.
const HTTPDrainTimeout = 10 * time.Second

// ControllerStopTimeout bounds Controller.Stop, leaving headroom inside ShutdownTimeout to close the pools.
const ControllerStopTimeout = 10 * time.Second

func main() {
	envfile := flag.Bool("envfile", false, "dev: load <root>/.env.example, .env, .env.local (process env wins)")
	root := flag.String("root", "", "repo root for -envfile (default: nearest ancestor of the cwd with .env.example)")
	healthcheck := flag.Bool("healthcheck", false, "GET this host's http role (PORT / QUEUE_HTTP_PORT) /wr/v1/.well-known/jwks.json; exit 0 on 2xx (container HEALTHCHECK)")
	flag.Parse()

	if *envfile {
		if err := loadEnvFiles(*root); err != nil {
			fmt.Fprintln(os.Stderr, "[queue] env files:", err)
			os.Exit(1)
		}
	}
	env := environ()
	if *healthcheck {
		os.Exit(runHealthcheck(env))
	}
	log := platform.NewLogger(env["LOG_LEVEL"])
	// adapters without an injected logger (JWKS fetch failures) log through slog.Default: keep it JSON on stdout
	slog.SetDefault(log)
	cfg, err := config.Load(env)
	if err != nil {
		log.Error("invalid configuration", "err", err.Error())
		os.Exit(1)
	}

	ctx, stopSignals := signal.NotifyContext(context.Background(), syscall.SIGTERM, syscall.SIGINT)
	go func() {
		<-ctx.Done()
		stopSignals() // a second signal kills the process (TS: process.once)
		// hard stop if something ignores its deadline (TS: setTimeout → process.exit(1))
		time.AfterFunc(ShutdownTimeout+time.Second, func() {
			log.Error("shutdown timed out")
			os.Exit(1)
		})
	}()
	if err := run(ctx, cfg, runOptions{Log: log, Lifecycle: platform.NewLogger("info"), Env: env}); err != nil {
		log.Error("queue "+cfg.Role+" failed", "err", err.Error())
		os.Exit(1)
	}
}

// runHealthcheck probes the http role on 127.0.0.1 (a static route: no Redis or PG round trip).
func runHealthcheck(env map[string]string) int {
	url := platform.LocalHealthURL(env, 3000, "/wr/v1/.well-known/jwks.json", "PORT", "QUEUE_HTTP_PORT")
	if err := platform.Healthcheck(url, 2*time.Second); err != nil {
		fmt.Fprintln(os.Stderr, "[queue] unhealthy:", err)
		return 1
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
	// node --env-file semantics: a later file overrides an earlier one, the process env overrides all.
	// LoadEnvFiles never overrides, so it gets the files in reverse.
	return platform.LoadEnvFiles(filepath.Join(root, ".env.local"), filepath.Join(root, ".env"), filepath.Join(root, ".env.example"))
}

type runOptions struct {
	Log *slog.Logger
	// Lifecycle logs start/stop lines whatever LOG_LEVEL is (TS console.info); nil = Log.
	Lifecycle *slog.Logger
	// Env is the raw environment (WR_DEV_EVENTS_PATH); nil = none.
	Env map[string]string
	// Listener: the http role serves on it instead of listening on cfg.Host:cfg.Port (tests).
	Listener net.Listener
	// WriterInterval overrides the TicketWriter's background flush interval (tests); 0 = the default.
	WriterInterval time.Duration
	// OnRedis sees the Redis client connect built for the role (tests).
	OnRedis func(*redis.Client)
}

// run starts cfg.Role and blocks until ctx is done (the signal), then shuts down within ShutdownTimeout.
// It returns an error when startup fails or shutdown does not complete in time.
func run(ctx context.Context, cfg config.Config, o runOptions) error {
	if o.Log == nil {
		o.Log = slog.Default()
	}
	if o.Lifecycle == nil {
		o.Lifecycle = o.Log
	}
	// OTLP export only when OTEL_EXPORTER_OTLP_ENDPOINT is set; else traceparent propagation only
	shutdownTracing, err := tracing.Init(ctx, "queue-"+cfg.Role)
	if err != nil {
		return fmt.Errorf("tracing: %w", err)
	}
	defer func() {
		tctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 2*time.Second)
		defer cancel()
		_ = shutdownTracing(tctx)
	}()
	if cfg.Role == "http" {
		return runHTTP(ctx, cfg, o)
	}
	return runController(ctx, cfg, o)
}

// dialIdentity is the queue's client of identity's gRPC (IDENTITY_GRPC): caller waiting-room, mTLS to the
// server named IDENTITY_GRPC_SERVER_NAME (default identity) when GRPC_TLS_* are set (required in production), ListLockedCustomers retried on
// UNAVAILABLE (a read), the block / unblock never.
func dialIdentity(cfg config.Config) (*grpc.ClientConn, error) {
	o := grpcx.ClientOptions{Caller: "waiting-room",
		RetryReads: []string{identityv1.CustomerAdminService_ListLockedCustomers_FullMethodName, "dticket.identity.v1.ProfileService/*"}}
	if cfg.GRPCTLS.Set() {
		tc, err := grpcx.ClientTLS(cfg.GRPCTLS, cfg.IdentityGRPCServerName) // "commerce" in the inprocess rollback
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

// QueueRedisReadTimeout bounds every Redis reply on both roles (explicit, not the 5 s go-redis default).
const QueueRedisReadTimeout = 3 * time.Second

// newQueueRedis: the one Redis client of both roles. No command retry (G6, I2): go-redis would re-send a
// Lua call whose reply timed out, Redis may already have run it, and join/leave/redeem/settle/advance are
// not idempotent. One dial attempt bounded by the read timeout (GO-API-128, chaos CH-03): a frozen Redis
// accepts the TCP connection and never answers the TLS handshake, so the go-redis defaults (5 s × 5 attempts)
// held each command, and with it /wr/v1/status, join and redeem, for 25 s instead of answering 503. The
// caller's 503 and the client's retry replace the dial retry.
func newQueueRedis(cfg config.Config) (*redis.Client, error) {
	return platform.NewRedisNoRetry(cfg.RedisURL, platform.RedisTuning{ReadTimeout: QueueRedisReadTimeout,
		DialTimeout: QueueRedisReadTimeout, DialerRetries: 1, CAFile: cfg.RedisCAFile})
}

func connect(ctx context.Context, cfg config.Config, o runOptions) (*redis.Client, *pgxpool.Pool, error) {
	rdb, err := newQueueRedis(cfg)
	if err != nil {
		return nil, nil, err
	}
	if o.OnRedis != nil {
		o.OnRedis(rdb)
	}
	var connectTimeout time.Duration
	if cfg.PgConnectTimeoutMs != nil {
		connectTimeout = time.Duration(*cfg.PgConnectTimeoutMs) * time.Millisecond
	}
	pool, err := platform.NewPGPool(ctx, cfg.DatabaseURL, int32(cfg.PgPoolMax), connectTimeout)
	if err != nil {
		_ = rdb.Close()
		return nil, nil, err
	}
	return rdb, pool, nil
}

func instanceID() string {
	h, _ := os.Hostname()
	return h + "-" + strconv.Itoa(os.Getpid())
}

func runHTTP(ctx context.Context, cfg config.Config, o runOptions) error {
	log := o.Log
	if cfg.Ring == nil || cfg.Signer == nil {
		return errors.New("http role without signing keys")
	}
	rdb, pool, err := connect(ctx, cfg, o)
	if err != nil {
		return err
	}
	defer pool.Close()
	defer rdb.Close()
	// the audit log (platform/auditlog; GO-API-131 phase 2): http and limit records of the waiting room,
	// fire-and-forget on a Kafka client of its own. Kafka down: dropped and counted, the queue is not touched.
	acfg := cfg.Audit
	acfg.Service, acfg.Log = "queue-http", log
	stopAudit, err := auditlog.Start(acfg)
	if err != nil {
		return fmt.Errorf("audit log: %w", err)
	}
	defer stopAudit()

	st := store.New(rdb, cfg.Qid)
	repo := pg.NewRepo(pool)
	var writerOpts []pg.WriterOption
	if o.WriterInterval > 0 {
		writerOpts = append(writerOpts, pg.WithInterval(o.WriterInterval))
	}
	hops := cfg.TrustProxyHops
	admin := cfg.AdminEnabled
	// identity's gRPC (caller waiting-room): the admin block / unblock (CustomerAdminService) and the
	// blocklist's locked set (ListLockedCustomers, paged, every 2 s; on error the last set is kept)
	icc, err := dialIdentity(cfg)
	if err != nil {
		return err
	}
	defer func() { _ = icc.Close() }()
	customers := identityv1.NewCustomerAdminServiceClient(icc)
	// the admin block: identity's Redis marker + the locked set from identity refreshed every 2 s (round 5 I5)
	blocked := blocklist.New(blocklist.Options{Redis: rdb, Source: blocklist.GRPCSource{Client: customers}, Log: log})
	bctx, stopBlocked := context.WithCancel(context.WithoutCancel(ctx))
	defer stopBlocked()
	go blocked.Run(bctx)
	srv, err := httpapi.NewServer(httpapi.Deps{
		Redis: rdb, Store: st, Repo: repo, Ring: *cfg.Ring, Signer: httpapi.NewSigner(cfg.Signer), Adapters: cfg.Adapters,
		Writer: pg.NewTicketWriter(repo, log, writerOpts...),
		// PG reads of the restorer get the same 3 s deadline as every other PG call on the http path
		Restorer:      controller.NewEntryRestorer(st, httpapi.NewDeadlineRepo(repo, 0), nil),
		InternalToken: cfg.InternalToken, NodeEnv: cfg.NodeEnv, InstanceID: instanceID(), Qid: cfg.Qid,
		TrustProxyHops: &hops, TrustProxyCIDRs: cfg.TrustProxyCIDRs, TrustCloudfrontHeader: cfg.TrustCloudfrontHeader,
		AdminEnabled: &admin, AdminRepo: repo, AdminStore: st, Log: log,
		// GO-API-124 F6: WR_RL_ME / WR_RL_REDEEM / WR_RL_RELEASE (unset = queue-http's defaults)
		AccountLimits: httpapi.AccountLimits{Me: httpapi.Limit(cfg.RlMe), Redeem: httpapi.Limit(cfg.RlRedeem),
			Release: httpapi.Limit(cfg.RlRelease)},
		FlagChallengeScore: cfg.FlagChallengeScore, // GO-API-124 F7: WR_FLAG_CHALLENGE_SCORE
		// round 4 I2: the admin block marker (Redis; the locked set from identity when Redis cannot answer)
		Blocked:   blocked.Blocked,
		Customers: wradmin.GRPCCustomers{Client: customers},
	})
	if err != nil {
		return err
	}

	ln := o.Listener
	if ln == nil {
		ln, err = net.Listen("tcp", net.JoinHostPort(cfg.Host, strconv.Itoa(cfg.Port)))
		if err != nil {
			_ = srv.Close(context.Background())
			return err
		}
	}
	// Fastify defaults: no request timeout, keep-alive 72 s (nginx keeps upstream connections open)
	// internal listener (WR_HTTP_INTERNAL_ADDR; tests: a free loopback port): /healthz, /readyz, /metrics.
	// Readiness: Redis is fatal (queue-http cannot work without it); PG is reported, not fatal (the
	// TicketWriter buffers and retries)
	ready := health.New(health.Ping("redis", func(ctx context.Context) error { return rdb.Ping(ctx).Err() }),
		health.Optional("postgres", pool.Ping)).WithLog(log)
	internalAddr := cfg.InternalAddr
	if o.Listener != nil {
		internalAddr = "127.0.0.1:0"
	}
	iln, err := net.Listen("tcp", internalAddr)
	if err != nil {
		_ = ln.Close()
		_ = srv.Close(context.Background())
		return fmt.Errorf("internal listener: %w", err)
	}
	ihs := &http.Server{Handler: health.InternalHandler(ready), ReadHeaderTimeout: 10 * time.Second}
	go func() { _ = ihs.Serve(iln) }()
	defer func() { _ = ihs.Close() }()
	o.Lifecycle.Info("queue http internal listening", "addr", iln.Addr().String())

	hs := &http.Server{Handler: tracing.HTTPMiddleware("queue-http")(srv), ReadHeaderTimeout: 30 * time.Second, IdleTimeout: 72 * time.Second}
	serveErr := make(chan error, 1)
	go func() { serveErr <- hs.Serve(ln) }()
	o.Lifecycle.Info("queue http listening", "addr", ln.Addr().String())

	select {
	case <-ctx.Done():
	case err := <-serveErr:
		_ = srv.Close(context.Background())
		return fmt.Errorf("http server: %w", err)
	}
	o.Lifecycle.Info("queue http shutting down")
	if err := shutdownHTTP(ctx, hs, srv.Close, HTTPDrainTimeout, ShutdownTimeout); err != nil {
		return err
	}
	o.Lifecycle.Info("queue http stopped")
	return nil
}

// serveControllerMetrics serves /metrics, /healthz and /readyz on WR_CONTROLLER_METRICS_PORT (plan port 3100) until
// ctx is done. Unset = no listener. A listen failure is logged, never fatal: metrics are not worth
// stopping the controller.
func serveControllerMetrics(ctx context.Context, env map[string]string, log *slog.Logger) {
	port := strings.TrimSpace(env["WR_CONTROLLER_METRICS_PORT"])
	if port == "" {
		return
	}
	mux := http.NewServeMux()
	mux.Handle("GET /metrics", metrics.Handler())
	ok := func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"status":"ok"}`))
	}
	mux.HandleFunc("GET /healthz", ok)
	// /readyz = /healthz: the controller serves no traffic (no k8s Service routes to it), and leadership is a
	// Redis lock, not readiness; the probe only tells that the process answers (deploy/k8s queue-controller)
	mux.HandleFunc("GET /readyz", ok)
	ln, err := net.Listen("tcp", ":"+port)
	if err != nil {
		log.Error("controller metrics listener", "port", port, "err", err.Error())
		return
	}
	hs := &http.Server{Handler: mux, ReadHeaderTimeout: 10 * time.Second}
	go func() { _ = hs.Serve(ln) }()
	go func() {
		<-ctx.Done()
		sctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), time.Second)
		defer cancel()
		_ = hs.Shutdown(sctx)
	}()
	log.Info("queue controller metrics listening", "addr", ln.Addr().String())
}

type httpShutdowner interface {
	Shutdown(ctx context.Context) error
}

// shutdownHTTP stops accepting and drains (hs.Shutdown, at most drain), then runs closeFn — the final
// TicketWriter flush, then flags — on a fresh context holding the rest of the total budget, so a slow
// drain cannot starve the flush (TS app.close()).
func shutdownHTTP(ctx context.Context, hs httpShutdowner, closeFn func(context.Context) error, drain, total time.Duration) error {
	deadline := time.Now().Add(total)
	base := context.WithoutCancel(ctx)
	dctx, cancelDrain := context.WithTimeout(base, drain)
	errShutdown := hs.Shutdown(dctx)
	cancelDrain()
	cctx, cancel := context.WithDeadline(base, deadline)
	defer cancel()
	errClose := closeFn(cctx)
	if err := errors.Join(errShutdown, errClose); err != nil {
		return fmt.Errorf("shutdown: %w", err)
	}
	if cctx.Err() != nil {
		return fmt.Errorf("shutdown: %w", cctx.Err())
	}
	return nil
}

func runController(ctx context.Context, cfg config.Config, o runOptions) error {
	log := o.Log
	rdb, pool, err := connect(ctx, cfg, o)
	if err != nil {
		return err
	}
	defer pool.Close()
	defer rdb.Close()

	// the brake's input (§6.4, B2): every api pod publishes its order-route health (apihealth); a silent
	// api counts as down. Mock metrics: /internal/dev/health (in queue-http) writes wr:{qid}:health and,
	// while fresh, overrides the api's report (tests and tools play the metrics pipeline)
	// Per queue (GO-API-124 F1): each role judges the orders of its own admissions (wr:{qid}:apiHealth); the
	// api's liveness (every pod silent → down) is global, read from wr:main:apiHealth by every role.
	dev := false
	if _, ok := cfg.Adapters.Metrics.(*adapters.DevMetrics); ok {
		dev = true
	}
	metricsFor := func(qid string) adapters.MetricsProvider {
		apiHealth := apihealth.NewReader(apihealth.ReaderOptions{Redis: rdb, Qid: qid})
		if dev {
			// the dev route's health of this queue (POST /internal/dev/health?q=…) overrides its api report
			return adapters.PreferFresh{Override: adapters.NewRedisHealthMetrics(rdb, qid), Base: apiHealth}
		}
		return apiHealth
	}
	// status.events: the catalog's events on sale and what is left of them (spec 06 §7.1, spec 01), from the
	// waitingroom.event_availability projection (AVAILABILITY_SOURCE=projection) or the tables (the rollback)
	var events adapters.EventAvailabilitySource = adapters.NewProjEventAvailability(pool, nil)
	if adapters.AvailabilitySource(cfg.AvailabilitySource).Tables() {
		events = adapters.NewPgEventAvailability(pool, nil)
	}
	orderEvents := controller.OrderEvents(cfg.OrderEvents)
	cctx, stopConsumers := context.WithCancel(context.WithoutCancel(ctx))
	defer stopConsumers()
	consumersDone, err := startConsumers(cctx, cfg, pool, rdb, log)
	if err != nil {
		return err
	}
	// One controller role per live queue: `main` always, plus each event queue with a non-ENDED session
	// (spec: per-event waiting rooms). Every role reads the global brake input above (wr:main:apiHealth) and
	// the ticket writers' lag (wr:main:writerLag); the order.paid consumer runs once, in the main role.
	// RedisEvents stays nil (a private sink per role, TS `new RedisEventSink()`): POST /internal/redis-events
	// runs in another process and reaches the controller through Redis.
	sup := controller.NewSupervisor(controller.SupervisorOptions{
		Redis: rdb, Pool: pool, MetricsFor: metricsFor, Events: events, Logger: log, StopTimeout: ControllerStopTimeout,
		OrderEvents: orderEvents, AutoResumeHealthy: cfg.AutoResumeHealthy,
	})
	serveControllerMetrics(ctx, o.Env, log)
	o.Lifecycle.Info("queue controller supervisor starting")
	supErr := sup.Run(ctx)
	stopConsumers()
	select {
	case <-consumersDone:
	case <-time.After(ControllerStopTimeout):
		log.Error("queue controller: kafka consumers did not stop in time")
	}
	if supErr != nil {
		return supErr
	}
	o.Lifecycle.Info("queue controller supervisor stopped")
	return nil
}

// carriedCleanupEvery is how often a controller deletes the carried projection's rows past pg.CarriedRetention.
const carriedCleanupEvery = time.Hour

// startConsumers starts the controller's Kafka consumer groups (plan services-split Task 13) until ctx is done;
// the returned channel closes once all of them have stopped. Every controller process runs them (Kafka spreads
// the partitions; the effects are idempotent):
//   - waitingroom.orders (WR_ORDER_EVENTS=kafka): order.paid frees the admission, order.* keep the carried
//     projection (controller.OrderSink), plus the projection's hourly cleanup; a first start reads only the last
//     WR_ORDER_EVENTS_LOOKBACK (30m) of the topic, committed offsets always win;
//   - waitingroom.availability (AVAILABILITY_SOURCE=projection): status.events' projection;
//   - waitingroom.event-state (always; plan services-split Task 14): catalog's events → waitingroom.event_state,
//     the gate switch's view of them, and the end of an event's gate when it is CANCELLED or ENDED (blocking);
//   - the relay of waitingroom.outbox (always): the session states and revocations commerce's guard projects
//     (one leader per schema by the periodic_lease row outbox.relay), and its hourly retention cleanup.
//
// Kafka down: the consumers wait and retry, the outbox rows stay pending; the tick goes on (carried and
// status.events from the last rows).
func startConsumers(ctx context.Context, cfg config.Config, pool *pgxpool.Pool, rdb *redis.Client, log *slog.Logger) (<-chan struct{}, error) {
	var runs []func(context.Context) error
	if !controller.OrderEvents(cfg.OrderEvents).Outbox() {
		sink := controller.NewOrderSink(controller.OrderSinkDeps{Stores: store.NewRegistry(rdb), Repo: pg.NewRepo(pool), Logger: log})
		c, err := kafkax.NewConsumer((&adapters.KafkaOrderSource{Sink: sink, Log: log, Lookback: cfg.OrderEventsLookback}).Config(cfg.KafkaBrokers).WithSecurity(cfg.KafkaSecurity))
		if err != nil {
			return nil, err
		}
		runs = append(runs, c.Run, func(ctx context.Context) error {
			t := time.NewTicker(carriedCleanupEvery)
			defer t.Stop()
			for {
				select {
				case <-ctx.Done():
					return nil
				case <-t.C:
					if n, err := pg.CleanupCarried(ctx, pool); err != nil {
						log.Warn("carried projection cleanup failed", "err", err.Error())
					} else if n > 0 {
						log.Info("carried projection cleaned up", "rows", n)
					}
				}
			}
		})
	}
	if !adapters.AvailabilitySource(cfg.AvailabilitySource).Tables() {
		c, err := kafkax.NewConsumer((&adapters.AvailabilityProjection{Pool: pool, Log: log}).Config(cfg.KafkaBrokers).WithSecurity(cfg.KafkaSecurity))
		if err != nil {
			return nil, err
		}
		runs = append(runs, c.Run)
	}
	es, err := kafkax.NewConsumer((&adapters.EventStateProjection{Repo: pg.NewRepo(pool), Actor: controller.SystemActor, Log: log}).
		Config(cfg.KafkaBrokers).WithSecurity(cfg.KafkaSecurity))
	if err != nil {
		return nil, err
	}
	producer, err := kafkax.NewProducer(kafkax.ProducerConfig{Brokers: cfg.KafkaBrokers, Security: cfg.KafkaSecurity, ClientID: "waitingroom-outbox-relay", Log: log})
	if err != nil {
		return nil, err
	}
	relay := outboxrelay.New(outboxrelay.Options{Pool: pool, Producer: producer, Routes: outboxrelay.WaitingRoomRoutes,
		Schema: config.Schema, Log: log})
	runs = append(runs, es.Run, relay.Run, func(ctx context.Context) error {
		t := time.NewTicker(time.Hour)
		defer t.Stop()
		for {
			select {
			case <-ctx.Done():
				return nil
			case <-t.C:
				if _, err := outboxrelay.Cleanup(ctx, pool); err != nil && ctx.Err() == nil {
					log.Warn("waitingroom outbox cleanup failed", "err", err.Error())
				}
			}
		}
	})
	done := make(chan struct{})
	var wg sync.WaitGroup
	for _, run := range runs {
		wg.Add(1)
		go func() { defer wg.Done(); _ = run(ctx) }()
	}
	go func() { wg.Wait(); producer.Close(); close(done) }()
	log.Info("queue controller consumers", "orderEvents", cfg.OrderEvents, "availability", cfg.AvailabilitySource,
		"brokers", strings.Join(cfg.KafkaBrokers, ","))
	return done, nil
}
