// Command ticketing is the ticketing service (plan services-split Task 5): it consumes the commerce order
// events (group ticketing), issues the tickets of a paid order in the ticketing schema (job tickets.issue)
// and publishes tickets.issued through the ticketing outbox and its relay.
//
// Listeners: TICKETING_HTTP_ADDR (default :4024): the public routes (internal/tickets/http: the buyer's
// GET /v1/me/tickets*, the check-in devices' /v1/checkin/* and the check-in backoffice API, routed by the gateway) and /healthz; TICKETING_INTERNAL_ADDR (default :9124, never
// published or routed): /healthz, /readyz, /metrics.
//
// Configuration is the process environment; with -envfile (dev only) the repo's .env.example, .env and
// .env.local are loaded first (process env wins), as for cmd/api.
//   - TICKETING_DATABASE_URL (else DATABASE_URL): the service's DSN, role svc_ticketing in deployments, e.g.
//     postgres://svc_ticketing:…@postgres:5432/dticket?search_path=ticketing. Without a search_path it is set to
//     ticketing; any other search_path is refused (unqualified SQL must land in the ticketing tables).
//   - KAFKA_BROKERS (default 127.0.0.1:19092), TICKETING_PG_MAX_CONNS (default 8), LOG_LEVEL.
//   - IDENTITY_JWKS_URL (default http://localhost:4021/v1/auth/.well-known/jwks.json), IDENTITY_ISSUER (default
//     dticket-identity), IDENTITY_AUDIENCE (default web): the buyer tokens (verified locally, cached JWKS). No
//     blocklist: a blocked customer may still read the tickets they hold.
//   - STAFF_AUTH_MODE (real | mock; default real): the staff auth of the check-in backoffice routes
//     (/v1/admin/shows/{id}/checkin/*, /v1/admin/checkin/*). mock (X-Dev-Staff) only in development / test;
//     real answers 401 until spec 04's staff auth exists.
//   - TICKET_SIGNING_KEYS, TICKET_SIGNING_ACTIVE_KID: the Ed25519 keys of the ticket QR (pnpm keys:dev / cmd/keys
//     in dev). Required outside APP_ENV=development / test (no start without them); in development their absence
//     is a WARN and paid orders wait for tickets (tickets.issue retries). The public keys are recorded in
//     ticket_signing_key at start.
//
// Run it only with TICKETING_MODE=service in the api (the default): with the api in inprocess both issue,
// which is safe (one set of tickets, one tickets.issued) but needless.
package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"log/slog"
	"net"
	"net/http"
	"net/url"
	"os"
	"os/signal"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"time"

	"github.com/dticket/backend/internal/api"
	"github.com/dticket/backend/internal/platform"
	platformhealth "github.com/dticket/backend/internal/platform/health"
	"github.com/dticket/backend/internal/platform/kafkax"
	"github.com/dticket/backend/internal/platform/tracing"
	"github.com/dticket/backend/internal/tickets"
	tickethttp "github.com/dticket/backend/internal/tickets/http"
	"github.com/dticket/backend/internal/tickets/qr"
	"github.com/dticket/backend/internal/wr/adapters"
)

type config struct {
	dev         bool
	databaseURL string
	brokers     []string
	security    kafkax.Security
	addr        string
	internal    string
	jwksURL     string
	issuer      string
	audience    string
	maxConns    int
	logLevel    string
	staffMock   bool
}

func loadConfig(env map[string]string) (config, error) {
	c := config{databaseURL: env["TICKETING_DATABASE_URL"], addr: env["TICKETING_HTTP_ADDR"], internal: env["TICKETING_INTERNAL_ADDR"],
		jwksURL: env["IDENTITY_JWKS_URL"], issuer: env["IDENTITY_ISSUER"], audience: env["IDENTITY_AUDIENCE"],
		logLevel: env["LOG_LEVEL"], maxConns: 8}
	if c.databaseURL == "" {
		c.databaseURL = env["DATABASE_URL"]
	}
	if c.databaseURL == "" {
		return c, errors.New("TICKETING_DATABASE_URL (or DATABASE_URL) is required")
	}
	switch sp := platform.SearchPathOf(c.databaseURL); sp {
	case "":
		u, err := platform.WithSearchPath(c.databaseURL, tickets.Schema)
		if err != nil {
			return c, fmt.Errorf("TICKETING_DATABASE_URL: %w", err)
		}
		c.databaseURL = u
	case tickets.Schema:
	default:
		return c, fmt.Errorf("TICKETING_DATABASE_URL: search_path %q, want %q", sp, tickets.Schema)
	}
	var err error
	if c.brokers, err = kafkax.ParseBrokers(env["KAFKA_BROKERS"]); err != nil {
		return c, fmt.Errorf("KAFKA_BROKERS: %w", err)
	}
	if c.security, err = kafkax.SecurityFromEnv(env); err != nil {
		return c, err
	}
	if c.addr == "" {
		c.addr = ":4024"
	}
	if c.internal == "" {
		c.internal = ":9124"
	}
	for name, a := range map[string]string{"TICKETING_HTTP_ADDR": c.addr, "TICKETING_INTERNAL_ADDR": c.internal} {
		if _, p, err := net.SplitHostPort(a); err != nil || p == "" {
			return c, fmt.Errorf("%s: %q is not host:port or :port", name, a)
		}
	}
	if c.jwksURL == "" {
		c.jwksURL = "http://localhost:4021/v1/auth/.well-known/jwks.json"
	}
	if u, err := url.Parse(c.jwksURL); err != nil || (u.Scheme != "http" && u.Scheme != "https") || u.Host == "" {
		return c, fmt.Errorf("IDENTITY_JWKS_URL: %q is not an http(s) URL", c.jwksURL)
	}
	if c.issuer == "" {
		c.issuer = "dticket-identity"
	}
	if c.audience == "" {
		c.audience = "web"
	}
	if v := strings.TrimSpace(env["TICKETING_PG_MAX_CONNS"]); v != "" {
		if c.maxConns, err = strconv.Atoi(v); err != nil || c.maxConns < 2 {
			return c, fmt.Errorf("TICKETING_PG_MAX_CONNS: %q is not an integer >= 2", v)
		}
	}
	c.dev = platform.IsDevelopment(env)
	switch m := strings.TrimSpace(env["STAFF_AUTH_MODE"]); m {
	case "", "real":
	case "mock":
		if !c.dev {
			return c, errors.New("STAFF_AUTH_MODE=mock is only accepted with APP_ENV=development or test")
		}
		c.staffMock = true
	default:
		return c, fmt.Errorf("STAFF_AUTH_MODE: unknown %q (mock | real)", m)
	}
	return c, nil
}

// staffAuth is the check-in backoffice routes' staff authenticator (STAFF_AUTH_MODE).
func (c config) staffAuth() adapters.StaffAuth {
	if c.staffMock {
		return adapters.MockStaffAuth{}
	}
	return adapters.RealStaffAuth{}
}

func main() {
	envfile := flag.Bool("envfile", false, "dev: load <root>/.env.example, .env, .env.local (process env wins)")
	root := flag.String("root", "", "repo root for -envfile (default: nearest ancestor of the cwd with .env.example)")
	healthcheck := flag.Bool("healthcheck", false, "GET this host's TICKETING_INTERNAL_ADDR /healthz; exit 0 on 2xx (container HEALTHCHECK)")
	flag.Parse()
	if *envfile {
		if err := loadEnvFiles(*root); err != nil {
			fmt.Fprintln(os.Stderr, "[ticketing] env files:", err)
			os.Exit(1)
		}
	}
	env := environ()
	cfg, err := loadConfig(env)
	if *healthcheck {
		port := 9124
		if err == nil {
			_, p, _ := net.SplitHostPort(cfg.internal)
			port, _ = strconv.Atoi(p)
		}
		if err := platform.Healthcheck("http://127.0.0.1:"+strconv.Itoa(port)+"/healthz", 2*time.Second); err != nil {
			fmt.Fprintln(os.Stderr, "[ticketing] unhealthy:", err)
			os.Exit(1)
		}
		os.Exit(0)
	}
	log := platform.NewLogger(env["LOG_LEVEL"])
	slog.SetDefault(log)
	if err != nil {
		log.Error("invalid configuration", "err", err.Error())
		os.Exit(1)
	}
	ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGTERM, syscall.SIGINT)
	defer stop()
	signer, err := tickets.LoadSigner(func(k string) string { return env[k] }, cfg.dev, log)
	if err != nil {
		log.Error("invalid configuration", "err", err.Error())
		os.Exit(1)
	}
	if signer != nil {
		log.Info("ticket signing keys loaded", "signer", signer.String())
	}
	if err := run(ctx, cfg, signer, log); err != nil {
		log.Error("ticketing failed", "err", err.Error())
		os.Exit(1)
	}
}

func run(ctx context.Context, cfg config, signer *qr.Signer, log *slog.Logger) error {
	shutdownTracing, err := tracing.Init(ctx, "ticketing")
	if err != nil {
		return fmt.Errorf("tracing: %w", err)
	}
	defer func() {
		tctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 5*time.Second)
		defer cancel()
		_ = shutdownTracing(tctx)
	}()
	pool, err := platform.NewPGPool(ctx, cfg.databaseURL, int32(cfg.maxConns), 0)
	if err != nil {
		return fmt.Errorf("postgres: %w", err)
	}
	defer pool.Close()
	producer, err := kafkax.NewProducer(kafkax.ProducerConfig{Brokers: cfg.brokers, Security: cfg.security, ClientID: "ticketing-outbox-relay", Log: log})
	if err != nil {
		return fmt.Errorf("kafka producer: %w", err)
	}
	defer producer.Close()

	// readiness: PG is fatal; Kafka is reported, never fatal (the consumer waits, the outbox keeps the rows)
	ready := platformhealth.New(platformhealth.Ping("postgres", pool.Ping),
		platformhealth.Optional("kafka", producer.Ping)).WithLog(log)
	iln, err := net.Listen("tcp", cfg.internal)
	if err != nil {
		return fmt.Errorf("listen %s: %w", cfg.internal, err)
	}
	ihs := &http.Server{Handler: platformhealth.InternalHandler(ready), ReadHeaderTimeout: 10 * time.Second}
	go func() { _ = ihs.Serve(iln) }()
	defer func() { _ = ihs.Close() }()

	auth := api.NewRemoteBuyerAuth(cfg.jwksURL, cfg.issuer, cfg.audience, log)
	ln, err := net.Listen("tcp", cfg.addr)
	if err != nil {
		return fmt.Errorf("listen %s: %w", cfg.addr, err)
	}
	hs := &http.Server{Handler: tickethttp.NewRouter(pool, auth, cfg.staffAuth(), log), ReadHeaderTimeout: 30 * time.Second, IdleTimeout: 72 * time.Second}
	serveErr := make(chan error, 1)
	go func() { serveErr <- hs.Serve(ln) }()
	log.Info("ticketing listening", "addr", ln.Addr().String(), "internal", iln.Addr().String(), "jwks", cfg.jwksURL)

	bctx, stopBackground := context.WithCancel(context.WithoutCancel(ctx))
	bgDone := make(chan error, 1)
	go func() {
		bgDone <- tickets.Run(bctx, tickets.RunOptions{Pool: pool, Brokers: cfg.brokers, KafkaSecurity: cfg.security, Producer: producer, Log: log,
			Signer: signer, Dev: cfg.dev})
	}()

	select {
	case <-ctx.Done():
	case err = <-serveErr:
		err = fmt.Errorf("http server: %w", err)
	case err = <-bgDone:
		bgDone <- err // read again below
	}
	log.Info("ticketing shutting down")
	sctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 15*time.Second)
	defer cancel()
	_ = hs.Shutdown(sctx)
	stopBackground()
	if berr := <-bgDone; err == nil {
		err = berr
	}
	log.Info("ticketing stopped")
	return err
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
