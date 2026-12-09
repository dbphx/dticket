package platform

import (
	"context"
	"fmt"
	"log/slog"
	"net/url"
	"os"
	"strings"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/dticket/backend/internal/platform/metrics"
)

// DefaultSearchPath is the search_path of a pool whose DSN names none: the legacy schema, where the tables
// of a process not yet extracted live. A service's DSN sets its own (…?search_path=commerce). Without this
// pin the owner role's default (service schemas first, migration 00018) would apply, and an unqualified
// outbox/job/inbox/periodic_lease/audit_log would resolve to a service schema's empty table.
const DefaultSearchPath = "public"

// NewPGPool creates a pgx pool and pings it. search_path comes from the DSN (a runtime parameter), else
// DefaultSearchPath; the pool's user and search_path are logged.
func NewPGPool(ctx context.Context, url string, maxConns int32, connectTimeout time.Duration) (*pgxpool.Pool, error) {
	cfg, err := pgxpool.ParseConfig(url)
	if err != nil {
		return nil, fmt.Errorf("parse pg url: %w", err)
	}
	if maxConns > 0 {
		cfg.MaxConns = maxConns
	}
	if connectTimeout > 0 {
		cfg.ConnConfig.ConnectTimeout = connectTimeout
	}
	sp, fromDSN := cfg.ConnConfig.RuntimeParams["search_path"]
	if !fromDSN || sp == "" {
		sp, fromDSN = DefaultSearchPath, false
		cfg.ConnConfig.RuntimeParams["search_path"] = sp
	}
	pool, err := pgxpool.NewWithConfig(ctx, cfg)
	if err != nil {
		return nil, fmt.Errorf("new pool: %w", err)
	}
	if err := pool.Ping(ctx); err != nil {
		pool.Close()
		return nil, fmt.Errorf("ping pg: %w", err)
	}
	if err := VerifySearchPath(ctx, pool, sp); err != nil {
		pool.Close()
		return nil, err
	}
	slog.Default().Info("pg pool", "user", cfg.ConnConfig.User, "search_path", sp, "search_path_from_dsn", fromDSN,
		"max_conns", cfg.MaxConns)
	return pool, nil
}

// VerifySearchPath checks that a connection of pool really runs with search_path want (compared without
// double quotes and spaces). Behind a transaction pooler (PgBouncer) a DSN startup parameter is not reliably
// kept, so the schema must come from the role's default (ALTER ROLE … SET search_path, migration 00030); this
// is the check that the role default and the pool agree.
func VerifySearchPath(ctx context.Context, pool *pgxpool.Pool, want string) error {
	var got string
	if err := pool.QueryRow(ctx, `SHOW search_path`).Scan(&got); err != nil {
		return fmt.Errorf("show search_path: %w", err)
	}
	norm := func(s string) string { return strings.NewReplacer(`"`, "", " ", "").Replace(s) }
	if norm(got) != norm(want) {
		return fmt.Errorf("pg search_path is %q, want %q: behind a transaction pooler the role default applies "+
			"(ALTER ROLE … SET search_path); a pool on another schema must connect directly", got, want)
	}
	return nil
}

// DevTestDatabasePrefix starts the name of the combined test database (testkit.TestDatabase, dticket_test):
// the only other name VerifyDatabase accepts, and only in development.
const DevTestDatabasePrefix = "dticket_test"

// VerifyDatabase checks that pool is connected to database want (GO-API-147, database per service). want is
// the calling service's own constant (app.Schema, api.CatalogSchema, identity.Schema, tickets.Schema,
// notification.Schema, wr config.Schema), never the DSN's dbname, which could not catch a wrong DSN. With dev
// (platform.IsDevelopment) a database whose name starts with DevTestDatabasePrefix is accepted too. Called by
// each service for every pool it opens (NewPGPool does not know the service).
func VerifyDatabase(ctx context.Context, pool *pgxpool.Pool, want string, dev bool) error {
	var got string
	if err := pool.QueryRow(ctx, `SELECT current_database()`).Scan(&got); err != nil {
		return fmt.Errorf("current_database: %w", err)
	}
	if got == want || (dev && strings.HasPrefix(got, DevTestDatabasePrefix)) {
		return nil
	}
	return fmt.Errorf("pg database is %q, want %q: check %s_DATABASE_URL", got, want, strings.ToUpper(want))
}

// DefaultPoolName is the pool label of a service that opens one pool.
const DefaultPoolName = "main"

// NewServicePGPool is NewPGPool followed by VerifyDatabase(want, dev): the pool constructor of every service
// pool (request, worker, risk, sale lock), so a DSN on another service's database refuses to start. The pool is
// exported on /metrics as pool "main" (NewNamedServicePGPool for a service with several).
func NewServicePGPool(ctx context.Context, url string, maxConns int32, connectTimeout time.Duration, want string, dev bool) (*pgxpool.Pool, error) {
	return NewNamedServicePGPool(ctx, url, maxConns, connectTimeout, want, dev, DefaultPoolName)
}

// NewNamedServicePGPool is NewServicePGPool for a service that opens several pools on one database: name tells
// them apart in the pool gauges (labels db = want, instance = PG_INSTANCE or "unknown", pool = name).
func NewNamedServicePGPool(ctx context.Context, url string, maxConns int32, connectTimeout time.Duration, want string, dev bool, name string) (*pgxpool.Pool, error) {
	pool, err := NewPGPool(ctx, url, maxConns, connectTimeout)
	if err != nil {
		return nil, err
	}
	if err := VerifyDatabase(ctx, pool, want, dev); err != nil {
		pool.Close()
		return nil, err
	}
	RegisterPoolMetrics(pool, want, name)
	return pool, nil
}

// RegisterPoolMetrics exports pool's pgxpool stats on /metrics (metrics.RegisterPool) with db = the database
// VerifyDatabase accepted (want), instance = env PG_INSTANCE (empty → "unknown"; never an error) and pool = name.
func RegisterPoolMetrics(pool *pgxpool.Pool, db, name string) {
	metrics.RegisterPool(db, os.Getenv("PG_INSTANCE"), name, func() metrics.PoolSnapshot {
		s := pool.Stat()
		return metrics.PoolSnapshot{Acquired: s.AcquiredConns(), Idle: s.IdleConns(), Total: s.TotalConns(), Max: s.MaxConns(),
			AcquireCount: s.AcquireCount(), AcquireDuration: s.AcquireDuration(), EmptyAcquireCount: s.EmptyAcquireCount()}
	})
}

// WithSearchPath returns the postgres URL raw with its search_path parameter set to searchPath (replacing
// one already there).
func WithSearchPath(raw, searchPath string) (string, error) {
	u, err := url.Parse(raw)
	if err != nil || (u.Scheme != "postgres" && u.Scheme != "postgresql") {
		return "", fmt.Errorf("not a postgres URL")
	}
	q := u.Query()
	q.Set("search_path", searchPath)
	u.RawQuery = q.Encode()
	return u.String(), nil
}

// SearchPathOf is the search_path parameter of the postgres URL raw ("" when it has none or raw does not parse).
func SearchPathOf(raw string) string {
	u, err := url.Parse(raw)
	if err != nil {
		return ""
	}
	return u.Query().Get("search_path")
}
