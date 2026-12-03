// Command notification is the notification service (plan services-split Task 6): it consumes tickets.issued
// (group notification), queues and delivers the ticket e-mail in the notification schema (job email.send:
// over SMTP when SMTP_HOST is set, else kept as LOGGED) and serves the backoffice e-mail routes
// /v1/admin/emails* (the gateway's :8081 routes them here). A resend asks commerce for the order's status
// (commerce.v1.OrderQueryService/GetOrderStatus, 300 ms, retried read; commerce down → 503).
//
// Listeners: NOTIFICATION_HTTP_ADDR (default :4025): the routes and /healthz; NOTIFICATION_INTERNAL_ADDR
// (default :9125, never published or routed): /healthz, /readyz, /metrics.
//
// Configuration is the process environment; with -envfile (dev only) the repo's .env.example, .env and
// .env.local are loaded first (process env wins), as for cmd/api.
//   - NOTIFICATION_DATABASE_URL (else DATABASE_URL): role svc_notification in deployments, e.g.
//     postgres://svc_notification:…@postgres:5432/dticket?search_path=notification. Without a search_path it
//     is set to notification; any other search_path is refused.
//   - COMMERCE_GRPC_ADDR (default 127.0.0.1:9023): commerce's gRPC (the api until Task 12). GRPC_TLS_CERT /
//     KEY / CA: the client's mTLS, required outside development / test.
//   - STAFF_AUTH_MODE (real | mock; mock only in development / test), KAFKA_BROKERS, SMTP_HOST, SMTP_PORT,
//     SMTP_USER, SMTP_PASSWORD, SMTP_FROM (as cmd/api), NOTIFICATION_PG_MAX_CONNS (default 8), LOG_LEVEL.
//
// Run it with NOTIFICATION_MODE=service in the api (the default). In the rollback (api NOTIFICATION_MODE=
// inprocess) scale it to 0: both would share the group, the job queue and the rows (no duplicate e-mail, the
// order is unique and a job runs once), but the backoffice routes would be served by whichever the gateway
// reaches.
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
	"github.com/dticket/backend/internal/mail"
	"github.com/dticket/backend/internal/notification"
	notifadmin "github.com/dticket/backend/internal/notification/admin"
	"github.com/dticket/backend/internal/platform"
	"github.com/dticket/backend/internal/platform/grpcx"
	platformhealth "github.com/dticket/backend/internal/platform/health"
	"github.com/dticket/backend/internal/platform/kafkax"
	"github.com/dticket/backend/internal/platform/tracing"
	"github.com/dticket/backend/internal/wr/adapters"
)

type config struct {
	databaseURL  string
	brokers      []string
	security     kafkax.Security
	addr         string
	internalAddr string
	commerceAddr string
	tls          grpcx.TLSFiles
	staffMock    bool
	smtp         mail.SMTPConfig
	webBaseURL   string
	maxConns     int
	logLevel     string
}

func loadConfig(env map[string]string) (config, error) {
	c := config{databaseURL: env["NOTIFICATION_DATABASE_URL"], addr: env["NOTIFICATION_HTTP_ADDR"],
		internalAddr: env["NOTIFICATION_INTERNAL_ADDR"], commerceAddr: env["COMMERCE_GRPC_ADDR"], logLevel: env["LOG_LEVEL"],
		maxConns: 8, tls: grpcx.TLSFilesFromEnv(env)}
	dev := platform.IsDevelopment(env)
	if c.databaseURL == "" {
		c.databaseURL = env["DATABASE_URL"]
	}
	if c.databaseURL == "" {
		return c, errors.New("NOTIFICATION_DATABASE_URL (or DATABASE_URL) is required")
	}
	switch sp := platform.SearchPathOf(c.databaseURL); sp {
	case "":
		u, err := platform.WithSearchPath(c.databaseURL, notification.Schema)
		if err != nil {
			return c, fmt.Errorf("NOTIFICATION_DATABASE_URL: %w", err)
		}
		c.databaseURL = u
	case notification.Schema:
	default:
		return c, fmt.Errorf("NOTIFICATION_DATABASE_URL: search_path %q, want %q", sp, notification.Schema)
	}
	var err error
	if c.brokers, err = kafkax.ParseBrokers(env["KAFKA_BROKERS"]); err != nil {
		return c, fmt.Errorf("KAFKA_BROKERS: %w", err)
	}
	if c.security, err = kafkax.SecurityFromEnv(env); err != nil {
		return c, err
	}
	if c.addr == "" {
		c.addr = ":4025"
	}
	if c.internalAddr == "" {
		c.internalAddr = ":9125"
	}
	if c.commerceAddr == "" {
		c.commerceAddr = "127.0.0.1:9023"
	}
	for name, a := range map[string]string{"NOTIFICATION_HTTP_ADDR": c.addr, "NOTIFICATION_INTERNAL_ADDR": c.internalAddr,
		"COMMERCE_GRPC_ADDR": c.commerceAddr} {
		if _, p, err := net.SplitHostPort(a); err != nil || p == "" {
			return c, fmt.Errorf("%s: %q is not host:port or :port", name, a)
		}
	}
	if err := c.tls.Validate(); err != nil {
		return c, err
	}
	if !dev && !c.tls.Set() {
		return c, errors.New("GRPC_TLS_CERT, GRPC_TLS_KEY and GRPC_TLS_CA are required outside development / test (mTLS to commerce)")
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
	if c.webBaseURL, err = mail.ParseWebBaseURL(env["WEB_BASE_URL"], dev); err != nil {
		return c, err
	}
	c.smtp = mail.SMTPConfig{Host: env["SMTP_HOST"], User: env["SMTP_USER"], Password: env["SMTP_PASSWORD"], From: env["SMTP_FROM"], Port: 587}
	if v := strings.TrimSpace(env["SMTP_PORT"]); v != "" {
		if c.smtp.Port, err = strconv.Atoi(v); err != nil || c.smtp.Port < 1 || c.smtp.Port > 65535 {
			return c, fmt.Errorf("SMTP_PORT: %q is not a port", v)
		}
	}
	if c.smtp.From == "" {
		c.smtp.From = "DTicket <no-reply@dticket.local>"
	}
	if v := strings.TrimSpace(env["NOTIFICATION_PG_MAX_CONNS"]); v != "" {
		if c.maxConns, err = strconv.Atoi(v); err != nil || c.maxConns < 2 {
			return c, fmt.Errorf("NOTIFICATION_PG_MAX_CONNS: %q is not an integer >= 2", v)
		}
	}
	return c, nil
}

func main() {
	envfile := flag.Bool("envfile", false, "dev: load <root>/.env.example, .env, .env.local (process env wins)")
	root := flag.String("root", "", "repo root for -envfile (default: nearest ancestor of the cwd with .env.example)")
	healthcheck := flag.Bool("healthcheck", false, "GET this host's NOTIFICATION_INTERNAL_ADDR /healthz; exit 0 on 2xx (container HEALTHCHECK)")
	flag.Parse()
	if *envfile {
		if err := loadEnvFiles(*root); err != nil {
			fmt.Fprintln(os.Stderr, "[notification] env files:", err)
			os.Exit(1)
		}
	}
	env := environ()
	cfg, err := loadConfig(env)
	if *healthcheck {
		port := 9125
		if err == nil {
			_, p, _ := net.SplitHostPort(cfg.internalAddr)
			port, _ = strconv.Atoi(p)
		}
		if err := platform.Healthcheck("http://127.0.0.1:"+strconv.Itoa(port)+"/healthz", 2*time.Second); err != nil {
			fmt.Fprintln(os.Stderr, "[notification] unhealthy:", err)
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
		log.Error("notification failed", "err", err.Error())
		os.Exit(1)
	}
}

func run(ctx context.Context, cfg config, log *slog.Logger) error {
	shutdownTracing, err := tracing.Init(ctx, "notification")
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
	var sender mail.Sender = mail.LogSender{Log: log}
	if cfg.smtp.Host != "" {
		s, err := mail.NewSMTPSender(cfg.smtp)
		if err != nil {
			return err
		}
		sender = s
		log.Info("ticket e-mail over SMTP", "host", cfg.smtp.Host, "port", cfg.smtp.Port, "auth", cfg.smtp.User != "")
	} else {
		log.Warn("ticket e-mail not sent: SMTP_HOST unset, messages are kept as LOGGED")
	}
	orders, err := notification.DialCommerce(ctx, cfg.commerceAddr, cfg.tls)
	if err != nil {
		return fmt.Errorf("commerce grpc: %w", err)
	}
	defer func() { _ = orders.Close() }()

	// readiness: PG is fatal; commerce is needed by the resend only (it answers 503 meanwhile), Kafka by the
	// consumer (it waits): neither makes the routes unready
	ready := platformhealth.New(platformhealth.Ping("postgres", pool.Ping)).WithLog(log)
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
	h := api.NewServer(api.Deps{Log: log, Service: "notification", Notification: notifadmin.New(pool, staff, orders, log)})
	ln, err := net.Listen("tcp", cfg.addr)
	if err != nil {
		return fmt.Errorf("listen %s: %w", cfg.addr, err)
	}
	hs := &http.Server{Handler: h, ReadHeaderTimeout: 30 * time.Second, IdleTimeout: 72 * time.Second}
	serveErr := make(chan error, 1)
	go func() { serveErr <- hs.Serve(ln) }()
	log.Info("notification listening", "addr", ln.Addr().String(), "internal", iln.Addr().String(), "commerce", cfg.commerceAddr)

	bctx, stopBackground := context.WithCancel(context.WithoutCancel(ctx))
	bgDone := make(chan struct{})
	go func() {
		_ = notification.Run(bctx, notification.RunOptions{Pool: pool, Brokers: cfg.brokers, KafkaSecurity: cfg.security, Sender: sender, Log: log,
			WebBaseURL: cfg.webBaseURL})
		close(bgDone)
	}()
	defer func() { stopBackground(); <-bgDone }()

	select {
	case <-ctx.Done():
	case err := <-serveErr:
		return fmt.Errorf("http server: %w", err)
	}
	log.Info("notification shutting down")
	sctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 15*time.Second)
	defer cancel()
	return hs.Shutdown(sctx)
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
