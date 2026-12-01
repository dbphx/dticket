// Command ticketing is the ticketing service (plan services-split Task 5): it consumes the commerce order
// events (group ticketing), issues the tickets of a paid order in the ticketing schema (job tickets.issue)
// and publishes tickets.issued through the ticketing outbox and its relay. Its only HTTP listener is the
// internal one (TICKETING_HTTP_ADDR, default :4024): /healthz, /readyz, /metrics.
//
// Configuration is the process environment; with -envfile (dev only) the repo's .env.example, .env and
// .env.local are loaded first (process env wins), as for cmd/api.
//   - TICKETING_DATABASE_URL (else DATABASE_URL): the service's DSN, role svc_ticketing in deployments, e.g.
//     postgres://svc_ticketing:…@postgres:5432/dticket?search_path=ticketing. Without a search_path it is set to
//     ticketing; any other search_path is refused (unqualified SQL must land in the ticketing tables).
//   - KAFKA_BROKERS (default 127.0.0.1:19092), TICKETING_PG_MAX_CONNS (default 8), LOG_LEVEL.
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
	"os"
	"os/signal"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"time"

	"github.com/dticket/backend/internal/platform"
	platformhealth "github.com/dticket/backend/internal/platform/health"
	"github.com/dticket/backend/internal/platform/kafkax"
	"github.com/dticket/backend/internal/platform/tracing"
	"github.com/dticket/backend/internal/tickets"
	"github.com/dticket/backend/internal/tickets/qr"
)

type config struct {
	dev         bool
	databaseURL string
	brokers     []string
	addr        string
	maxConns    int
	logLevel    string
}

func loadConfig(env map[string]string) (config, error) {
	c := config{databaseURL: env["TICKETING_DATABASE_URL"], addr: env["TICKETING_HTTP_ADDR"], logLevel: env["LOG_LEVEL"], maxConns: 8}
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
	if c.addr == "" {
		c.addr = ":4024"
	}
	if _, p, err := net.SplitHostPort(c.addr); err != nil || p == "" {
		return c, fmt.Errorf("TICKETING_HTTP_ADDR: %q is not host:port or :port", c.addr)
	}
	if v := strings.TrimSpace(env["TICKETING_PG_MAX_CONNS"]); v != "" {
		if c.maxConns, err = strconv.Atoi(v); err != nil || c.maxConns < 2 {
			return c, fmt.Errorf("TICKETING_PG_MAX_CONNS: %q is not an integer >= 2", v)
		}
	}
	c.dev = platform.IsDevelopment(env)
	return c, nil
}

func main() {
	envfile := flag.Bool("envfile", false, "dev: load <root>/.env.example, .env, .env.local (process env wins)")
	root := flag.String("root", "", "repo root for -envfile (default: nearest ancestor of the cwd with .env.example)")
	healthcheck := flag.Bool("healthcheck", false, "GET this host's TICKETING_HTTP_ADDR /healthz; exit 0 on 2xx (container HEALTHCHECK)")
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
		port := 4024
		if err == nil {
			_, p, _ := net.SplitHostPort(cfg.addr)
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
	producer, err := kafkax.NewProducer(kafkax.ProducerConfig{Brokers: cfg.brokers, ClientID: "ticketing-outbox-relay", Log: log})
	if err != nil {
		return fmt.Errorf("kafka producer: %w", err)
	}
	defer producer.Close()

	// readiness: PG is fatal; Kafka is reported, never fatal (the consumer waits, the outbox keeps the rows)
	ready := platformhealth.New(platformhealth.Ping("postgres", pool.Ping),
		platformhealth.Optional("kafka", producer.Ping)).WithLog(log)
	ln, err := net.Listen("tcp", cfg.addr)
	if err != nil {
		return fmt.Errorf("listen %s: %w", cfg.addr, err)
	}
	hs := &http.Server{Handler: platformhealth.InternalHandler(ready), ReadHeaderTimeout: 10 * time.Second}
	go func() { _ = hs.Serve(ln) }()
	defer func() { _ = hs.Close() }()
	log.Info("ticketing listening", "addr", ln.Addr().String())

	err = tickets.Run(ctx, tickets.RunOptions{Pool: pool, Brokers: cfg.brokers, Producer: producer, Log: log,
		Signer: signer, Dev: cfg.dev})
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
