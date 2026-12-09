// Command identity is the identity service (plan services-split Task 8): buyer login (OTP, password),
// sessions with rotating refresh tokens, the access-token JWKS every other service verifies against, the
// buyer's profile (/v1/me, /v1/me/account, /v1/me/password), the dev routes (/dev/*, IDENTITY_DEV=1 in a dev
// environment only), its gRPC (ProfileService, CustomerAdminService) and the relay of identity.outbox
// (identity.customer.state → dticket.identity.customer-state.v1).
//
// Listeners: IDENTITY_HTTP_ADDR (default :4021): the routes and /healthz (the gateway routes /v1/auth/*,
// /v1/me, /v1/me/account, /v1/me/password and /dev/* here); IDENTITY_GRPC_ADDR (default :9021, never
// published): gRPC, plaintext with the header identity in dev, mTLS outside (GRPC_TLS_*);
// IDENTITY_INTERNAL_ADDR (default :9121, never published or routed): /healthz, /readyz, /metrics.
//
// Configuration is the process environment; with -envfile (dev only) the repo's .env.example, .env and
// .env.local are loaded first (process env wins), as for cmd/api.
//   - IDENTITY_DATABASE_URL (required; DATABASE_URL is never read): role svc_identity in deployments, e.g.
//     postgres://svc_identity:…@pgbouncer:6432/identity?search_path=identity. Without a search_path it is set
//     to identity; any other search_path is refused, and a database other than identity at pool start
//     (platform.VerifyDatabase).
//   - The identity settings of cmd/api (api.LoadIdentityConfig): IDENTITY_PRIVATE_JWK, IDENTITY_KID,
//     IDENTITY_ISSUER, IDENTITY_AUDIENCE, OTP_PEPPER, OTP_MODE, IDENTITY_DEV, COOKIE_INSECURE,
//     TRUST_PROXY_HOPS / _CIDRS; REDIS_URL, KAFKA_BROKERS, GRPC_TLS_*, IDENTITY_PG_MAX_CONNS (default 10),
//     LOG_LEVEL.
//
// Operator task: identity -backfill-customer-state writes one identity.customer.state outbox row per customer
// (the identity chain's migration 00002 already does it once on deploy; re-running is harmless: commerce's
// projection skips versions it has).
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
	"strconv"
	"strings"
	"syscall"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/redis/go-redis/v9"
	"google.golang.org/grpc"

	"github.com/dticket/backend/internal/api"
	"github.com/dticket/backend/internal/blocklist"
	"github.com/dticket/backend/internal/identity"
	"github.com/dticket/backend/internal/platform"
	"github.com/dticket/backend/internal/platform/auditlog"
	platformhealth "github.com/dticket/backend/internal/platform/health"
	"github.com/dticket/backend/internal/platform/kafkax"
	"github.com/dticket/backend/internal/platform/outboxrelay"
	"github.com/dticket/backend/internal/platform/proxyaddr"
	"github.com/dticket/backend/internal/platform/tracing"
)

type config struct {
	api.Config
	addr, internalAddr, grpcAddr string
	maxConns                     int
}

func loadConfig(env map[string]string) (config, error) {
	ic, err := api.LoadIdentityConfig(env)
	if err != nil {
		return config{}, err
	}
	c := config{Config: ic, addr: env["IDENTITY_HTTP_ADDR"], internalAddr: env["IDENTITY_INTERNAL_ADDR"],
		grpcAddr: env["IDENTITY_GRPC_ADDR"], maxConns: 10}
	if c.DatabaseURL, err = databaseURL(env); err != nil {
		return c, err
	}
	if c.addr == "" {
		c.addr = ":4021"
	}
	if c.internalAddr == "" {
		c.internalAddr = ":9121"
	}
	if c.grpcAddr == "" {
		c.grpcAddr = ":9021"
	}
	ports := map[string]string{}
	for name, a := range map[string]string{"IDENTITY_HTTP_ADDR": c.addr, "IDENTITY_INTERNAL_ADDR": c.internalAddr, "IDENTITY_GRPC_ADDR": c.grpcAddr} {
		_, p, err := net.SplitHostPort(a)
		if err != nil || p == "" {
			return c, fmt.Errorf("%s: %q is not host:port or :port", name, a)
		}
		if other, dup := ports[p]; dup {
			return c, fmt.Errorf("%s and %s use the same port %s", name, other, p)
		}
		ports[p] = name
	}
	if v := strings.TrimSpace(env["IDENTITY_PG_MAX_CONNS"]); v != "" {
		if c.maxConns, err = strconv.Atoi(v); err != nil || c.maxConns < 2 {
			return c, fmt.Errorf("IDENTITY_PG_MAX_CONNS: %q is not an integer >= 2", v)
		}
	}
	return c, nil
}

// databaseURL is IDENTITY_DATABASE_URL (required; DATABASE_URL is never read, GO-API-147) with search_path
// identity.
func databaseURL(env map[string]string) (string, error) {
	u := env["IDENTITY_DATABASE_URL"]
	if u == "" {
		return "", errors.New("IDENTITY_DATABASE_URL is required")
	}
	switch sp := platform.SearchPathOf(u); sp {
	case "":
		out, err := platform.WithSearchPath(u, identity.Schema)
		if err != nil {
			return "", fmt.Errorf("IDENTITY_DATABASE_URL: %w", err)
		}
		return out, nil
	case identity.Schema:
		return u, nil
	default:
		return "", fmt.Errorf("IDENTITY_DATABASE_URL: search_path %q, want %q", sp, identity.Schema)
	}
}

func main() {
	envfile := flag.Bool("envfile", false, "dev: load <root>/.env.example, .env, .env.local (process env wins)")
	root := flag.String("root", "", "repo root for -envfile (default: nearest ancestor of the cwd with .env.example)")
	healthcheck := flag.Bool("healthcheck", false, "GET this host's IDENTITY_INTERNAL_ADDR /healthz; exit 0 on 2xx (container HEALTHCHECK)")
	backfill := flag.Bool("backfill-customer-state", false, "write one identity.customer.state outbox row per customer, then exit")
	batch := flag.Int("batch", identity.BackfillBatch, "customers per backfill transaction")
	flag.Parse()
	if *envfile {
		if err := loadEnvFiles(*root); err != nil {
			fmt.Fprintln(os.Stderr, "[identity] env files:", err)
			os.Exit(1)
		}
	}
	env := environ()
	if *healthcheck {
		port := "9121"
		if a := env["IDENTITY_INTERNAL_ADDR"]; a != "" {
			if _, p, err := net.SplitHostPort(a); err == nil && p != "" {
				port = p
			}
		}
		if err := platform.Healthcheck("http://127.0.0.1:"+port+"/healthz", 2*time.Second); err != nil {
			fmt.Fprintln(os.Stderr, "[identity] unhealthy:", err)
			os.Exit(1)
		}
		os.Exit(0)
	}
	log := platform.NewLogger(env["LOG_LEVEL"])
	slog.SetDefault(log)
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	if *backfill {
		n, err := runBackfill(ctx, env, *batch, log)
		if err != nil {
			log.Error("customer state backfill failed", "written", n, "err", err.Error())
			os.Exit(1)
		}
		log.Info("customer state backfill done", "written", n)
		return
	}
	cfg, err := loadConfig(env)
	if err != nil {
		log.Error("invalid configuration", "err", err.Error())
		os.Exit(1)
	}
	if err := run(ctx, cfg, log); err != nil {
		log.Error("identity failed", "err", err.Error())
		os.Exit(1)
	}
}

func run(ctx context.Context, cfg config, log *slog.Logger) error {
	shutdownTracing, err := tracing.Init(ctx, "identity")
	if err != nil {
		return fmt.Errorf("tracing: %w", err)
	}
	defer func() {
		tctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 5*time.Second)
		defer cancel()
		_ = shutdownTracing(tctx)
	}()
	pool, err := platform.NewServicePGPool(ctx, cfg.DatabaseURL, int32(cfg.maxConns), 0, identity.Schema, cfg.DevEnv)
	if err != nil {
		return fmt.Errorf("postgres: %w", err)
	}
	defer pool.Close()
	rdb, err := NewIdentityRedis(cfg.RedisURL, cfg.RedisCAFile)
	if err != nil {
		return fmt.Errorf("redis: %w", err)
	}
	defer rdb.Close()
	signer, err := NewSigner(cfg.Config, log)
	if err != nil {
		return err
	}
	// the audit log (platform/auditlog): sign-in, refresh and account writes, fire-and-forget on its own Kafka
	// client; flushed for ≤ 2 s when the process stops
	acfg := cfg.Audit
	acfg.Service, acfg.Log = "identity", log
	stopAudit, err := auditlog.Start(acfg)
	if err != nil {
		return fmt.Errorf("audit log: %w", err)
	}
	defer stopAudit()
	tp, err := proxyaddr.New(&cfg.TrustProxyHops, cfg.TrustProxyCIDRs)
	if err != nil {
		return err
	}
	id := identity.New(identity.Options{Pool: pool, Redis: rdb, Log: log, Signer: signer, Pepper: cfg.OtpPepper,
		Dev: cfg.IdentityDev, CookieInsecure: cfg.CookieInsecure, OtpMode: cfg.OtpMode, TrustProxy: tp})
	// /v1/me: identity's own keys and its own locked set (its customer table, every 2 s) beside the marker
	blocked := blocklist.New(blocklist.Options{Redis: rdb, Source: identity.LockedCustomers{Pool: pool}, Log: log})
	bctx, stopBlocked := context.WithCancel(context.WithoutCancel(ctx))
	defer stopBlocked()
	go blocked.Run(bctx)
	auth := api.NewBuyerAuth(api.BuyerAuthOptions{Issuer: cfg.IdentityIssuer, Audience: cfg.IdentityAudience, Keys: id.Keys, Log: log,
		Blocked: blocked.Blocked})
	id.WithAuth(auth.Middleware)
	admin := &identity.Admin{Pool: pool, Redis: rdb, Log: log}

	// identity.outbox → Kafka: the relay is the only producer and never on a request path (Kafka down: the
	// rows wait, dticket_outbox_pending{schema="identity"})
	producer, err := kafkax.NewProducer(kafkax.ProducerConfig{Brokers: cfg.KafkaBrokers, Security: cfg.KafkaSecurity, ClientID: "identity-outbox-relay", Log: log})
	if err != nil {
		return fmt.Errorf("kafka producer: %w", err)
	}
	defer producer.Close()
	relay := outboxrelay.New(outboxrelay.Options{Pool: pool, Producer: producer, Routes: outboxrelay.IdentityRoutes, Schema: identity.Schema, Log: log})
	rctx, stopRelay := context.WithCancel(context.WithoutCancel(ctx))
	relayDone := make(chan struct{})
	go func() { _ = relay.Run(rctx); close(relayDone) }()
	defer func() { stopRelay(); <-relayDone }()
	go cleanupLoop(rctx, pool, log)

	ready := platformhealth.New(platformhealth.Ping("postgres", pool.Ping),
		platformhealth.Optional("redis", func(ctx context.Context) error { return rdb.Ping(ctx).Err() }),
		platformhealth.Optional("kafka", producer.Ping)).WithLog(log)
	iln, err := net.Listen("tcp", cfg.internalAddr)
	if err != nil {
		return fmt.Errorf("listen %s: %w", cfg.internalAddr, err)
	}
	ihs := &http.Server{Handler: platformhealth.InternalHandler(ready), ReadHeaderTimeout: 10 * time.Second}
	go func() { _ = ihs.Serve(iln) }()
	defer func() { _ = ihs.Close() }()

	gs, err := identity.NewGRPCServer(identity.GRPCServerOptions{Log: log, Dev: cfg.DevEnv, TLS: cfg.GRPCTLS, Admin: admin})
	if err != nil {
		return fmt.Errorf("grpc server: %w", err)
	}
	ready.GRPC(gs)
	gln, err := net.Listen("tcp", cfg.grpcAddr)
	if err != nil {
		return fmt.Errorf("listen %s: %w", cfg.grpcAddr, err)
	}
	go func() { _ = gs.Serve(gln) }()
	defer stopGRPC(gs, 5*time.Second)

	h := api.NewServer(api.Deps{Log: log, Service: "identity", Identity: id,
		Audit: auditlog.Middleware(auditlog.HTTPOptions{ClientIP: tp.RequestIP})})
	ln, err := net.Listen("tcp", cfg.addr)
	if err != nil {
		return fmt.Errorf("listen %s: %w", cfg.addr, err)
	}
	hs := &http.Server{Handler: h, ReadHeaderTimeout: 30 * time.Second, IdleTimeout: 72 * time.Second}
	serveErr := make(chan error, 1)
	go func() { serveErr <- hs.Serve(ln) }()
	log.Info("identity listening", "addr", ln.Addr().String(), "grpc", gln.Addr().String(), "internal", iln.Addr().String(),
		"dev_routes", cfg.IdentityDev)

	select {
	case <-ctx.Done():
	case err := <-serveErr:
		return fmt.Errorf("http server: %w", err)
	}
	log.Info("identity shutting down")
	sctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 15*time.Second)
	defer cancel()
	return hs.Shutdown(sctx)
}

// cleanupLoop deletes published identity.outbox rows past retention, hourly.
func cleanupLoop(ctx context.Context, pool *pgxpool.Pool, log *slog.Logger) {
	t := time.NewTicker(time.Hour)
	defer t.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-t.C:
		}
		if n, err := outboxrelay.Cleanup(ctx, pool); err != nil && ctx.Err() == nil {
			log.Warn("identity outbox cleanup failed", "err", err.Error())
		} else if n > 0 {
			log.Info("identity outbox cleanup", "deleted", n)
		}
	}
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

// NewSigner loads IDENTITY_PRIVATE_JWK; without it (dev / test only, LoadIdentityConfig enforces that) the
// key is generated per boot, so tokens die with the process.
func NewSigner(cfg api.Config, log *slog.Logger) (*identity.Signer, error) {
	if cfg.PrivateJWK != "" {
		return identity.NewSigner(cfg.PrivateJWK, cfg.Kid, cfg.IdentityIssuer, cfg.IdentityAudience)
	}
	log.Warn("IDENTITY_PRIVATE_JWK unset: using an ephemeral signing key (dev only; run pnpm keys:dev)")
	return identity.GenerateSigner(cfg.Kid, cfg.IdentityIssuer, cfg.IdentityAudience)
}

// NewIdentityRedis is identity's Redis client: no command retry (its scripts are not idempotent), short
// timeouts and one dial attempt (an outage is a fast 503), as cmd/api's identity client.
func NewIdentityRedis(url, caFile string) (*redis.Client, error) {
	return platform.NewRedisNoRetry(url, platform.RedisTuning{ReadTimeout: 500 * time.Millisecond, DialTimeout: 250 * time.Millisecond, DialerRetries: 1, CAFile: caFile})
}

func runBackfill(ctx context.Context, env map[string]string, batch int, log *slog.Logger) (int, error) {
	url, err := databaseURL(env)
	if err != nil {
		return 0, err
	}
	pool, err := platform.NewNamedServicePGPool(ctx, url, 2, 0, identity.Schema, platform.IsDevelopment(env), "backfill")
	if err != nil {
		return 0, fmt.Errorf("postgres: %w", err)
	}
	defer pool.Close()
	return identity.BackfillState(ctx, pool, batch, log)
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
