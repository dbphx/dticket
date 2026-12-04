// Command eventlog is the event log service (docs/superpowers/specs/2026-12-04-eventlog-clickhouse-design.md,
// phase 1): consumer group eventlog reads every domain topic from its start and batch-inserts the records into
// ClickHouse (database eventlog; offsets are committed only after the insert is acknowledged), and it serves
// the backoffice route GET /v1/admin/trace (the gateway's :8081 routes it here). It is not on the buy path:
// with this service, ClickHouse or both down, selling is unaffected and Kafka's retention (7 d) is the buffer.
//
// Listeners: EVENTLOG_HTTP_ADDR (default :4026): the route and /healthz; EVENTLOG_INTERNAL_ADDR (default
// :9126, never published or routed): /healthz, /readyz (Kafka and ClickHouse reachable), /metrics.
//
// Configuration is the process environment; with -envfile (dev only) the repo's .env.example, .env and
// .env.local are loaded first (process env wins), as for the other services.
//   - EVENTLOG_CLICKHOUSE_ADDR (default 127.0.0.1:19000, the compose port on the host; native protocol),
//     EVENTLOG_CLICKHOUSE_USER (default eventlog), EVENTLOG_CLICKHOUSE_PASSWORD (required outside development /
//     test), EVENTLOG_CLICKHOUSE_DATABASE (default eventlog), EVENTLOG_CLICKHOUSE_TLS (true | false).
//   - EVENTLOG_TTL_SHORT_DAYS (default 90: http and limit rows, phase 2), EVENTLOG_TTL_LONG_DAYS (default 400:
//     every other row): applied to the tables at start.
//   - EVENTLOG_BATCH_ROWS (default 20000), EVENTLOG_BATCH_BYTES (default 33554432 = 32 MiB), EVENTLOG_FLUSH_MS
//     (default 1000): the member's batch, across all its partitions, is stored with one insert at the first of
//     the three; rows and bytes are also what the process holds while ClickHouse is down.
//   - KAFKA_BROKERS, KAFKA_TLS, KAFKA_CA_FILE, KAFKA_SASL_*, STAFF_AUTH_MODE (real | mock; mock only in
//     development / test), LOG_LEVEL.
//
// The schema (internal/eventlog/schema/*.sql) is applied at start, and again until it succeeds when ClickHouse
// is not reachable yet: the consumer starts after it. Replicas share the partitions of the group.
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

	"github.com/dticket/backend/internal/api"
	"github.com/dticket/backend/internal/eventlog"
	"github.com/dticket/backend/internal/platform"
	platformhealth "github.com/dticket/backend/internal/platform/health"
	"github.com/dticket/backend/internal/platform/kafkax"
	"github.com/dticket/backend/internal/platform/tracing"
	"github.com/dticket/backend/internal/wr/adapters"
)

type config struct {
	brokers      []string
	security     kafkax.Security
	addr         string
	internalAddr string
	store        eventlog.StoreConfig
	staffMock    bool
	batchRows    int
	batchBytes   int
	flush        time.Duration
}

func loadConfig(env map[string]string) (config, error) {
	c := config{addr: env["EVENTLOG_HTTP_ADDR"], internalAddr: env["EVENTLOG_INTERNAL_ADDR"], batchRows: 20000, batchBytes: 32 << 20, flush: time.Second,
		store: eventlog.StoreConfig{Addr: strings.TrimSpace(env["EVENTLOG_CLICKHOUSE_ADDR"]), Database: strings.TrimSpace(env["EVENTLOG_CLICKHOUSE_DATABASE"]),
			Username: env["EVENTLOG_CLICKHOUSE_USER"], Password: env["EVENTLOG_CLICKHOUSE_PASSWORD"], TTLShortDays: 90, TTLLongDays: 400}}
	dev := platform.IsDevelopment(env)
	var err error
	if c.brokers, err = kafkax.ParseBrokers(env["KAFKA_BROKERS"]); err != nil {
		return c, fmt.Errorf("KAFKA_BROKERS: %w", err)
	}
	if c.security, err = kafkax.SecurityFromEnv(env); err != nil {
		return c, err
	}
	if c.addr == "" {
		c.addr = ":4026"
	}
	if c.internalAddr == "" {
		c.internalAddr = ":9126"
	}
	if c.store.Addr == "" {
		c.store.Addr = "127.0.0.1:19000"
	}
	if c.store.Username == "" {
		c.store.Username = "eventlog"
	}
	if c.store.Database == "" {
		c.store.Database = "eventlog"
	}
	for name, a := range map[string]string{"EVENTLOG_HTTP_ADDR": c.addr, "EVENTLOG_INTERNAL_ADDR": c.internalAddr} {
		if _, p, err := net.SplitHostPort(a); err != nil || p == "" {
			return c, fmt.Errorf("%s: %q is not host:port or :port", name, a)
		}
	}
	if h, p, err := net.SplitHostPort(c.store.Addr); err != nil || h == "" || p == "" {
		return c, fmt.Errorf("EVENTLOG_CLICKHOUSE_ADDR: %q is not host:port", c.store.Addr)
	}
	if c.store.Password == "" && !dev {
		return c, errors.New("EVENTLOG_CLICKHOUSE_PASSWORD is required outside development / test")
	}
	if v := strings.TrimSpace(env["EVENTLOG_CLICKHOUSE_TLS"]); v != "" {
		if c.store.TLS, err = strconv.ParseBool(v); err != nil {
			return c, fmt.Errorf("EVENTLOG_CLICKHOUSE_TLS %q: want true or false", v)
		}
	}
	for _, f := range []struct {
		name     string
		dst      *int
		min, max int
	}{
		{"EVENTLOG_TTL_SHORT_DAYS", &c.store.TTLShortDays, 1, 3650},
		{"EVENTLOG_TTL_LONG_DAYS", &c.store.TTLLongDays, 1, 3650},
		{"EVENTLOG_BATCH_ROWS", &c.batchRows, 1, 1000000},
		{"EVENTLOG_BATCH_BYTES", &c.batchBytes, 64 << 10, 1 << 30},
	} {
		if v := strings.TrimSpace(env[f.name]); v != "" {
			n, err := strconv.Atoi(v)
			if err != nil || n < f.min || n > f.max {
				return c, fmt.Errorf("%s: %q is not an integer in %d..%d", f.name, v, f.min, f.max)
			}
			*f.dst = n
		}
	}
	if v := strings.TrimSpace(env["EVENTLOG_FLUSH_MS"]); v != "" {
		n, err := strconv.Atoi(v)
		if err != nil || n < 10 || n > 60000 {
			return c, fmt.Errorf("EVENTLOG_FLUSH_MS: %q is not an integer in 10..60000", v)
		}
		c.flush = time.Duration(n) * time.Millisecond
	}
	switch m := strings.TrimSpace(env["STAFF_AUTH_MODE"]); m {
	case "", "real":
	case "mock":
		if !dev {
			return c, errors.New("STAFF_AUTH_MODE=mock is only accepted with APP_ENV=development or test")
		}
		c.staffMock = true
	default:
		return c, fmt.Errorf("STAFF_AUTH_MODE: unknown %q (mock | real)", m)
	}
	return c, nil
}

func main() {
	envfile := flag.Bool("envfile", false, "dev: load <root>/.env.example, .env, .env.local (process env wins)")
	root := flag.String("root", "", "repo root for -envfile (default: nearest ancestor of the cwd with .env.example)")
	healthcheck := flag.Bool("healthcheck", false, "GET this host's EVENTLOG_INTERNAL_ADDR /healthz; exit 0 on 2xx (container HEALTHCHECK)")
	flag.Parse()
	if *envfile {
		if err := loadEnvFiles(*root); err != nil {
			fmt.Fprintln(os.Stderr, "[eventlog] env files:", err)
			os.Exit(1)
		}
	}
	env := environ()
	cfg, err := loadConfig(env)
	if *healthcheck {
		port := 9126
		if err == nil {
			_, p, _ := net.SplitHostPort(cfg.internalAddr)
			port, _ = strconv.Atoi(p)
		}
		if err := platform.Healthcheck("http://127.0.0.1:"+strconv.Itoa(port)+"/healthz", 2*time.Second); err != nil {
			fmt.Fprintln(os.Stderr, "[eventlog] unhealthy:", err)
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
	if err := run(ctx, cfg, log); err != nil {
		log.Error("eventlog failed", "err", err.Error())
		os.Exit(1)
	}
}

func run(ctx context.Context, cfg config, log *slog.Logger) error {
	shutdownTracing, err := tracing.Init(ctx, "eventlog")
	if err != nil {
		return fmt.Errorf("tracing: %w", err)
	}
	defer func() {
		tctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 5*time.Second)
		defer cancel()
		_ = shutdownTracing(tctx)
	}()
	store, err := eventlog.OpenStore(cfg.store)
	if err != nil {
		return err
	}
	defer func() { _ = store.Close() }()
	cons, err := eventlog.NewConsumer(eventlog.ConsumerConfig{Brokers: cfg.brokers, Security: cfg.security, Sink: store, Log: log,
		MaxRows: cfg.batchRows, MaxBytes: cfg.batchBytes, FlushInterval: cfg.flush})
	if err != nil {
		return err
	}

	ready := platformhealth.New(platformhealth.Ping("clickhouse", store.Ping), platformhealth.Ping("kafka", cons.Ping)).WithLog(log)
	iln, err := net.Listen("tcp", cfg.internalAddr)
	if err != nil {
		return fmt.Errorf("listen %s: %w", cfg.internalAddr, err)
	}
	ihs := &http.Server{Handler: platformhealth.InternalHandler(ready), ReadHeaderTimeout: 10 * time.Second}
	go func() { _ = ihs.Serve(iln) }()
	defer func() { _ = ihs.Close() }()

	var staff adapters.StaffAuth = adapters.RealStaffAuth{}
	if cfg.staffMock {
		staff = adapters.MockStaffAuth{}
	}
	h := api.NewServer(api.Deps{Log: log, Service: "eventlog", Trace: eventlog.NewModule(store, staff, log)})
	ln, err := net.Listen("tcp", cfg.addr)
	if err != nil {
		return fmt.Errorf("listen %s: %w", cfg.addr, err)
	}
	hs := &http.Server{Handler: h, ReadHeaderTimeout: 30 * time.Second, IdleTimeout: 72 * time.Second}
	serveErr := make(chan error, 1)
	go func() { serveErr <- hs.Serve(ln) }()
	log.Info("eventlog listening", "addr", ln.Addr().String(), "internal", iln.Addr().String(), "clickhouse", cfg.store.Addr,
		"database", cfg.store.Database)

	// the schema first (retried while ClickHouse is down: the routes answer 503 meanwhile), then the consumer.
	// It runs on its own context so that a shutdown lets it store and commit what it holds.
	bctx, stopBackground := context.WithCancel(context.WithoutCancel(ctx))
	bgDone := make(chan struct{})
	go func() {
		defer close(bgDone)
		if !migrate(bctx, store, log) {
			return
		}
		if err := cons.Run(bctx); err != nil {
			log.Error("eventlog consumer stopped", "err", err.Error())
		}
	}()
	defer func() { stopBackground(); <-bgDone }()

	select {
	case <-ctx.Done():
	case err := <-serveErr:
		return fmt.Errorf("http server: %w", err)
	}
	log.Info("eventlog shutting down")
	sctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 15*time.Second)
	defer cancel()
	return hs.Shutdown(sctx)
}

// migrate applies the schema until it succeeds; false when ctx ends first.
func migrate(ctx context.Context, store *eventlog.Store, log *slog.Logger) bool {
	wait := time.Second
	for {
		mctx, cancel := context.WithTimeout(ctx, 30*time.Second)
		changed, err := store.Migrate(mctx)
		cancel()
		if err == nil {
			log.Info("eventlog schema ready", "applied", changed)
			return true
		}
		if ctx.Err() != nil {
			return false
		}
		log.Warn("eventlog schema not applied yet, retrying", "retry_in", wait.String(), "err", err.Error())
		t := time.NewTimer(wait)
		select {
		case <-ctx.Done():
			t.Stop()
			return false
		case <-t.C:
		}
		wait = min(wait*2, 15*time.Second)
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
	return platform.LoadEnvFiles(filepath.Join(root, ".env.local"), filepath.Join(root, ".env"), filepath.Join(root, ".env.example"))
}
